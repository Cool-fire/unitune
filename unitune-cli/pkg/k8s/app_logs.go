package k8s

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const appLogsTailLines = 100 // per copy

// appLogs prints the logs of all copies of an app
type appLogs struct {
	client *K8sClient
	follow bool
	copies map[types.UID]*copyLogs // that still exist
	known  int                     // copies so far, also those that are gone

	mu       sync.Mutex // guards the rest, so that lines of different copies do not mix
	out      io.Writer
	messages io.Writer
	marked   bool   // each line starts with the name of its copy
	notice   string // the last one about an app without logs
}

// copyLogs remembers what has been printed of one copy, so that a new connection can go on from there
type copyLogs struct {
	pod     string
	name    string       // short, for the user
	newest  atomic.Int32 // number of the container's newest run
	run     int32        // number of the run that was read last, or -1
	tail    bool         // start with the last lines only
	warned  bool         // that it cannot be read, since the last time that worked
	message string       // the last one from Kubernetes
	reading atomic.Bool  // guards the rest

	first, last time.Time
	seen        map[int64]int // number of printed lines by time, from the same second as the last one
}

// AppLogs writes the last logs of every copy of the app to out. With follow, it goes on until ctx ends.
// Everything that is not a log line goes to messages.
func (c *K8sClient) AppLogs(ctx context.Context, name string, follow bool, out, messages io.Writer) error {
	info, pods, err := c.describeApp(ctx, name)
	if err != nil {
		return err
	}
	l := &appLogs{client: c, follow: follow, copies: map[types.UID]*copyLogs{}, out: out, messages: messages}
	l.explainMissing(info, pods)
	copies := l.withLogs(pods, true)
	if follow {
		return l.readOn(ctx, name, copies)
	}
	var errs []error
	for _, copy := range copies {
		if err := l.read(ctx, copy); err != nil {
			errs = append(errs, fmt.Errorf("failed to read the logs of copy %s: %w", copy.name, err))
		}
	}
	return errors.Join(errs...)
}

// readOn reads the copies until ctx ends or the app is deleted, and looks for new copies in between
func (l *appLogs) readOn(ctx context.Context, name string, copies []*copyLogs) error {
	ctx, stop := context.WithCancelCause(ctx)
	var readers sync.WaitGroup
	defer readers.Wait()
	defer stop(nil)
	ticker := time.NewTicker(appCheckInterval)
	defer ticker.Stop()

	warned := false
	warn := func(err error) {
		if !warned && ctx.Err() == nil {
			l.say("Warning: could not check the app, will keep trying: %v", err)
		}
		warned = true
	}
	for {
		for _, copy := range copies {
			// A copy whose last reader ended may have been restarted, or only the connection was lost
			if !copy.reading.CompareAndSwap(false, true) {
				continue
			}
			readers.Go(func() {
				defer copy.reading.Store(false)
				var failed *writeError
				err := l.read(ctx, copy)
				if errors.As(err, &failed) {
					stop(failed)
				} else if err != nil && !copy.warned && ctx.Err() == nil {
					l.say("Warning: could not read the logs of copy %s, will keep trying: %v", copy.name, err)
				}
				copy.warned = err != nil
			})
		}

		select {
		case <-ctx.Done():
			if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
				return cause
			}
			return nil // Ctrl+C
		case <-ticker.C:
		}

		info, pods, err := l.client.describeApp(ctx, name)
		if errors.Is(err, errNoApp) {
			l.say("App %s was deleted. This ends once its copies have stopped.", name)
			time.AfterFunc(copiesStopTimeout, func() { stop(nil) })
			readers.Wait()
			return nil
		}
		if err != nil {
			warn(err)
			continue
		}
		warned = false
		l.explainMissing(info, pods)
		copies = l.withLogs(pods, false)
	}
}

// withLogs returns the copies that have logs, oldest first. With more than one, it turns on the marks.
func (l *appLogs) withLogs(pods []corev1.Pod, tail bool) []*copyLogs {
	var copies []*copyLogs
	maps.DeleteFunc(l.copies, func(uid types.UID, copy *copyLogs) bool {
		return !copy.reading.Load() && !slices.ContainsFunc(pods, func(pod corev1.Pod) bool { return pod.UID == uid })
	})
	slices.SortFunc(pods, func(a, b corev1.Pod) int { return a.CreationTimestamp.Compare(b.CreationTimestamp.Time) })
	for _, pod := range pods {
		if !hasLogs(pod) {
			continue
		}
		copy := l.copies[pod.UID]
		if copy == nil {
			copy = &copyLogs{pod: pod.Name, name: copyName(pod), run: -1, tail: tail}
			l.copies[pod.UID] = copy
			l.known++
		}
		copy.newest.Store(int32(restarts(pod)))
		copies = append(copies, copy)
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.marked && l.known > 1 {
		l.marked = true
		if !tail {
			fmt.Fprintln(l.messages, "ℹ️  Another copy has started, so from here each line begins with the name of its copy.")
		}
	}
	return copies
}

// hasLogs reports whether the app in this pod has started at least once
func hasLogs(pod corev1.Pod) bool {
	status := findContainerStatus(pod.Status.ContainerStatuses, appContainer)
	return status != nil && status.State.Running != nil || hasStopped(pod)
}

// copyName shortens the name of a pod to its version and its random end, such as 00002-x7k9q
func copyName(pod corev1.Pod) string {
	version := strings.TrimPrefix(pod.Labels[revisionLabel], pod.Labels[appLabel]+"-")
	return version + "-" + pod.Name[strings.LastIndex(pod.Name, "-")+1:]
}

// explainMissing says why there are no logs, if that is the case and not yet known
func (l *appLogs) explainMissing(info AppInfo, pods []corev1.Pod) {
	name, notice := info.Settings.Name, ""
	switch {
	case slices.ContainsFunc(pods, hasLogs):
	case info.Copies > 0 || info.Status == StatusStarting || info.Status == StatusUpdating:
		notice = fmt.Sprintf("App %s has no logs yet: %s", name, cmp.Or(info.Problem, "it is starting"))
	case strings.HasPrefix(info.Status, statusIdle):
		notice = fmt.Sprintf("App %s is idle, so it has no logs: they are gone once a copy stops.\nOpen %s to start it, which can take a few minutes.", name, info.URL)
	default:
		notice = fmt.Sprintf("App %s has no copy, so it has no logs: they are gone once a copy stops.\n`unitune deployment describe %s` shows its problem.", name, name)
	}
	if notice != "" && notice != l.notice {
		l.say("%s", notice)
		if l.follow && l.notice == "" {
			l.say("Waiting for a copy. Ctrl+C stops this command.")
		}
	}
	l.notice = notice
}

func (l *appLogs) say(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(l.messages, format+"\n", args...)
}

// read prints what the copy has written since the last time. With follow, it goes on until this run of the app ends.
func (l *appLogs) read(ctx context.Context, copy *copyLogs) error {
	newest := copy.newest.Load()
	if copy.run >= 0 && copy.run != newest {
		// The last reader may have missed the end of the run before. Kubernetes keeps only that one.
		err := l.stream(ctx, copy, corev1.PodLogOptions{Previous: true})
		// A bad request means there is none. After a second failure, the new run matters more.
		if err != nil && !apierrors.IsBadRequest(err) && !copy.warned {
			return err
		}
	}
	copy.run = newest
	err := l.stream(ctx, copy, corev1.PodLogOptions{Follow: l.follow})
	if apierrors.IsNotFound(err) {
		l.say("Copy %s is gone, and its logs with it.", copy.name)
		return nil
	}
	return err
}

// stream prints the lines of one run of the app that have not been printed yet.
// Without Previous, Kubernetes takes the run before while the app is between two runs.
func (l *appLogs) stream(ctx context.Context, copy *copyLogs, options corev1.PodLogOptions) error {
	options.Container = appContainer
	options.Timestamps = true // tells which lines are new
	resumed := !copy.last.IsZero()
	if resumed {
		since := metav1.NewTime(copy.last.Truncate(time.Second)) // Kubernetes only takes whole seconds
		options.SinceTime = &since
	} else if copy.tail {
		options.TailLines = new(int64(appLogsTailLines))
	}
	stream, err := l.client.clientset.CoreV1().Pods(AppNamespace).GetLogs(copy.pod, &options).Stream(ctx)
	if err != nil {
		return err
	}
	defer stream.Close()
	copy.tail = false

	printed := maps.Clone(copy.seen)
	reader := bufio.NewReader(stream)
	for {
		// shortcut: holds a whole line in memory. Kubernetes starts a new log file every 10 MB, so that is about the longest
		line, err := reader.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return err // half a line comes again in full
		}
		if len(line) > 0 {
			stamp, text, _ := bytes.Cut(line, []byte(" "))
			written, parseErr := time.Parse(time.RFC3339Nano, string(stamp))
			switch {
			case parseErr != nil: // a message from Kubernetes, as every line of the app has a time
				if message := string(bytes.TrimSpace(line)); message != copy.message {
					l.say("%s", message)
					copy.message = message
				}
			case resumed && written.Before(copy.first): // was left out on purpose at the start
			case printed[written.UnixNano()] > 0:
				printed[written.UnixNano()]--
			default:
				if err := l.print(copy.name, text); err != nil {
					return err
				}
				copy.remember(written)
			}
		}
		if err == io.EOF {
			return nil
		}
	}
}

func (c *copyLogs) remember(written time.Time) {
	if c.first.IsZero() {
		c.first = written
	}
	if second := written.Truncate(time.Second); second.After(c.last.Truncate(time.Second)) {
		c.seen = map[int64]int{}
	}
	if written.After(c.last) {
		c.last = written
	}
	c.seen[written.UnixNano()]++
}

// writeError means that the user's side cannot take more lines, so reading on makes no sense
type writeError struct{ error }

func (l *appLogs) print(copyName string, line []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.marked {
		line = slices.Concat([]byte("["+copyName+"] "), line)
	}
	if !bytes.HasSuffix(line, []byte("\n")) {
		line = append(line, '\n')
	}
	if _, err := l.out.Write(line); err != nil {
		return &writeError{err}
	}
	return nil
}
