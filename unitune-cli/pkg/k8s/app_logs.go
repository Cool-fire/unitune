package k8s

import (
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
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// appLogs prints the logs of all copies of an app
type appLogs struct {
	client *K8sClient
	follow bool
	uid    types.UID               // of the app, as a new one can get the same name
	copies map[types.UID]*copyLogs // that still exist
	known  int                     // copies so far, also those that are gone
	warned bool                    // that the app cannot be checked, since the last check that worked

	mu       sync.Mutex // guards the rest, so that lines of different copies do not mix
	out      io.Writer
	messages io.Writer
	marked   bool   // each line starts with the name of its copy
	notice   string // the last one about an app without logs
}

// AppLogs writes the last logs of every copy of the app to out. With follow, it goes on until ctx ends.
// Everything that is not a log line goes to messages.
func (c *K8sClient) AppLogs(ctx context.Context, name string, follow bool, out, messages io.Writer) error {
	info, pods, err := c.describeApp(ctx, name)
	if err != nil {
		return err
	}
	l := &appLogs{client: c, follow: follow, uid: info.uid, copies: map[types.UID]*copyLogs{}, out: out, messages: messages}
	l.explainMissing(info, pods)
	copies := l.updateCopies(pods, true)
	if follow {
		return l.readOn(ctx, name, copies)
	}
	var errs []error
	for _, logs := range copies {
		if err := l.read(ctx, logs); err != nil {
			errs = append(errs, fmt.Errorf("failed to read the logs of copy %s: %w", logs.name, err))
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

	for {
		for _, logs := range copies {
			// A copy whose last reader ended may have been restarted, or only the connection was lost
			if !logs.reading.CompareAndSwap(false, true) {
				continue
			}
			readers.Go(func() {
				defer logs.reading.Store(false)
				if err := l.readOrWarn(ctx, logs); err != nil {
					stop(err)
				}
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

		var err error
		if copies, err = l.checkCopies(ctx, name, copies); err != nil {
			l.say("App %s was deleted. This ends once its copies have stopped.", name)
			time.AfterFunc(copiesStopTimeout, func() { stop(nil) })
			readers.Wait()
			return nil
		}
	}
}

// readOrWarn reads the copy. It only returns an error if the user's side takes no more lines, as others may pass.
func (l *appLogs) readOrWarn(ctx context.Context, logs *copyLogs) error {
	err := l.read(ctx, logs)
	warned := logs.warned
	logs.warned = err != nil

	var failed *writeError
	if errors.As(err, &failed) {
		return failed
	}
	if err != nil && !warned && ctx.Err() == nil {
		l.say("Warning: could not read the logs of copy %s, will keep trying: %v", logs.name, err)
	}
	return nil
}

// checkCopies returns the copies to read by now, or the same ones if the check fails.
// An error means that the app was deleted.
func (l *appLogs) checkCopies(ctx context.Context, name string, copies []*copyLogs) ([]*copyLogs, error) {
	info, pods, err := l.client.describeApp(ctx, name)
	if err == nil && info.uid != l.uid {
		err = errNoApp // another app has its name now
	}
	if errors.Is(err, errNoApp) {
		return nil, err
	}
	if err != nil {
		if !l.warned && ctx.Err() == nil {
			l.say("Warning: could not check the app, will keep trying: %v", err)
		}
		l.warned = true
		return copies, nil
	}
	l.warned = false
	l.explainMissing(info, pods)
	return l.updateCopies(pods, false), nil
}

// updateCopies forgets the copies that are gone, adds new ones and returns those that have logs, oldest first
func (l *appLogs) updateCopies(pods []corev1.Pod, atStart bool) []*copyLogs {
	maps.DeleteFunc(l.copies, func(uid types.UID, logs *copyLogs) bool {
		return !logs.reading.Load() && !slices.ContainsFunc(pods, func(pod corev1.Pod) bool { return pod.UID == uid })
	})
	slices.SortFunc(pods, func(a, b corev1.Pod) int { return a.CreationTimestamp.Compare(b.CreationTimestamp.Time) })
	var copies []*copyLogs
	for _, pod := range pods {
		if !hasLogs(pod) {
			continue
		}
		logs := l.copies[pod.UID]
		if logs == nil {
			logs = &copyLogs{pod: pod.Name, name: copyName(pod), run: -1, tail: atStart}
			l.copies[pod.UID] = logs
			l.known++
		}
		logs.newest.Store(int32(restarts(pod)))
		copies = append(copies, logs)
	}
	l.markIfSeveral(atStart)
	return copies
}

// markIfSeveral starts each line with the name of its copy from the second copy on
func (l *appLogs) markIfSeveral(atStart bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.marked || l.known < 2 {
		return
	}
	l.marked = true
	if !atStart {
		fmt.Fprintln(l.messages, "ℹ️  Another copy has started, so from here each line begins with the name of its copy.")
	}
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
