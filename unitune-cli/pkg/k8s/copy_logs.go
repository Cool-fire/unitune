package k8s

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const appLogsTailLines = 100 // per copy

// copyLogs remembers what has been read of one copy, so that a new connection can go on from there
type copyLogs struct {
	pod     string
	name    string       // short, for the user
	newest  atomic.Int32 // number of the container's newest run
	run     int32        // number of the run that was read last, or -1
	tail    bool         // start with the last lines only
	warned  bool         // that it cannot be read, since the last time that worked
	message string       // the last one from Kubernetes
	printed printedLines
	reading atomic.Bool // guards the rest
}

// read prints what the copy has written since the last time. With follow, it goes on until this run of the app ends.
func (l *appLogs) read(ctx context.Context, logs *copyLogs) error {
	newest := logs.newest.Load()
	if logs.run >= 0 && logs.run != newest {
		// The last reader may have missed the end of the run before. Kubernetes keeps only that one.
		err := l.stream(ctx, logs, corev1.PodLogOptions{Previous: true})
		var failed *writeError
		// A bad request means there is none. After a second failure to read it, the new run matters more.
		if errors.As(err, &failed) || err != nil && !apierrors.IsBadRequest(err) && !logs.warned {
			return err
		}
	}
	logs.run = newest
	err := l.stream(ctx, logs, corev1.PodLogOptions{Follow: l.follow})
	if apierrors.IsNotFound(err) {
		l.say("Copy %s is gone, and its logs with it.", logs.name)
		return nil
	}
	return err
}

// stream prints the lines of one run of the app that have not been printed yet.
// Without Previous, Kubernetes takes the run before while the app is between two runs.
func (l *appLogs) stream(ctx context.Context, logs *copyLogs, options corev1.PodLogOptions) error {
	logs.addOptions(&options)
	stream, err := l.client.clientset.CoreV1().Pods(AppNamespace).GetLogs(logs.pod, &options).Stream(ctx)
	if err != nil {
		return err
	}
	defer stream.Close()
	logs.tail = false

	isRepeated := logs.printed.repeats()
	reader := bufio.NewReader(stream)
	for {
		// shortcut: holds a whole line in memory. Kubernetes starts a new log file every 10 MB, so that is about the longest
		line, err := reader.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return err // half a line comes again in full
		}
		if len(line) > 0 {
			if err := l.printNew(logs, line, isRepeated); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
	}
}

// addOptions asks for the lines from where the last connection ended
func (c *copyLogs) addOptions(options *corev1.PodLogOptions) {
	options.Container = appContainer
	options.Timestamps = true // tells which lines are new
	if last := c.printed.last; !last.IsZero() {
		since := metav1.NewTime(last.Truncate(time.Second)) // Kubernetes only takes whole seconds
		options.SinceTime = &since
	} else if c.tail {
		options.TailLines = new(int64(appLogsTailLines))
	}
}

// printNew prints a line as Kubernetes sends it, unless it is repeated
func (l *appLogs) printNew(logs *copyLogs, line []byte, isRepeated func(written time.Time) bool) error {
	stamp, text, _ := bytes.Cut(line, []byte(" "))
	written, err := time.Parse(time.RFC3339Nano, string(stamp))
	if err != nil { // a message from Kubernetes, as every line of the app has a time
		if message := string(bytes.TrimSpace(line)); message != logs.message {
			l.say("%s", message)
			logs.message = message
		}
		return nil
	}
	if isRepeated(written) {
		return nil
	}
	if err := l.print(logs.name, text); err != nil {
		return err
	}
	logs.printed.add(written)
	return nil
}

// printedLines remembers which lines of a copy were printed, by the time they were written
type printedLines struct {
	first, last time.Time     // zero if there are none
	seen        map[int64]int // number of lines by time, from the same second as the last one
}

func (p *printedLines) add(written time.Time) {
	if p.first.IsZero() {
		p.first = written
	}
	if second := written.Truncate(time.Second); second.After(p.last.Truncate(time.Second)) {
		p.seen = map[int64]int{}
	}
	if written.After(p.last) {
		p.last = written
	}
	p.seen[written.UnixNano()]++
}

// repeats returns a function that reports, for each line of a new connection in turn, whether it must be skipped
func (p *printedLines) repeats() func(written time.Time) bool {
	first, left := p.first, maps.Clone(p.seen)
	return func(written time.Time) bool {
		if written.Before(first) { // was left out on purpose at the start
			return true
		}
		if left[written.UnixNano()] > 0 {
			left[written.UnixNano()]--
			return true
		}
		return false
	}
}
