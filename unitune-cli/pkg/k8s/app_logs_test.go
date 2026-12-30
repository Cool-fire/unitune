package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"
)

// newLogsClient talks to a cluster with an app, the pods that pods returns and the logs that logs writes
func newLogsClient(t *testing.T, pods func() []corev1.Pod, logs func(w http.ResponseWriter, pod string, query url.Values)) *K8sClient {
	app := deployedApp(t, testApp, "true-1", "true-1", "True", "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch path.Base(r.URL.Path) {
		case "true":
			json.NewEncoder(w).Encode(app)
		case "pods":
			json.NewEncoder(w).Encode(corev1.PodList{Items: pods()})
		case "log":
			if r.URL.Query().Get("container") != appContainer {
				t.Errorf("reads the logs of %s", r.URL)
			}
			logs(w, path.Base(path.Dir(r.URL.Path)), r.URL.Query())
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewK8sClient(&rest.Config{Host: server.URL}, BuildNamespace)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestAppLogs(t *testing.T) {
	long := strings.Repeat("x", 300_000)
	first, second := copyOf("true", "true-1", "ready"), copyOf("true", "true-2", "crashing")
	for name, tc := range map[string]struct {
		pods    []corev1.Pod
		want    string
		message string
		wantErr string
	}{
		"idle":              {message: "App true is idle, so it has no logs: they are gone once a copy stops.\nOpen http://true to start it"},
		"not started yet":   {pods: []corev1.Pod{copyOf("true", "true-1", "pulling")}, message: "has no logs yet: downloading the image"},
		"one copy":          {pods: []corev1.Pod{first}, want: "a\n\n" + long + "\nno line break\n"},
		"two, one unusable": {pods: []corev1.Pod{first, second}, want: "[1-ready] a\n[1-ready] \n[1-ready] " + long + "\n[1-ready] no line break\n", message: "cannot find the log\n", wantErr: "machine is gone"},
	} {
		t.Run(name, func(t *testing.T) {
			client := newLogsClient(t, func() []corev1.Pod { return tc.pods }, func(w http.ResponseWriter, pod string, query url.Values) {
				if query.Get("tailLines") != "100" || query.Has("follow") || query.Has("previous") {
					t.Errorf("got %v", query)
				}
				if pod == second.Name {
					http.Error(w, "machine is gone", http.StatusInternalServerError)
					return
				}
				const at = "2026-01-01T00:00:01.000000001Z "
				io.WriteString(w, at+"a\n"+at+"\n")
				if len(tc.pods) > 1 {
					io.WriteString(w, "cannot find the log\ncannot find the log\n")
				}
				io.WriteString(w, at+long+"\n"+at+"no line break")
			})
			var out, messages bytes.Buffer
			err := client.AppLogs(t.Context(), "true", false, &out, &messages)
			if (tc.wantErr == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("got error %v, want %q", err, tc.wantErr)
			}
			if out.String() != tc.want {
				t.Errorf("got %d characters, want %d: %.300s", out.Len(), len(tc.want), out.String())
			}
			if (tc.message == "") != (messages.Len() == 0) || !strings.Contains(messages.String(), tc.message) || strings.Count(messages.String(), "cannot find") > 1 {
				t.Errorf("got message %q, want %q", messages.String(), tc.message)
			}
		})
	}
}

func TestFollowLogs(t *testing.T) {
	const second1, second2 = "2026-01-01T00:00:01.", "2026-01-01T00:00:02."
	var mu sync.Mutex
	step := 0 // goes up with every connection to the first copy
	client := newLogsClient(t, func() []corev1.Pod {
		mu.Lock()
		defer mu.Unlock()
		if step == 0 {
			step = 1
			return nil // idle at first
		}
		pod := copyOf("true", "true-1", "ready")
		if step < 4 {
			return []corev1.Pod{pod}
		}
		pod.Status.ContainerStatuses[0].RestartCount = 1
		return []corev1.Pod{pod, copyOf("true", "true-2", "ready")}
	}, func(w http.ResponseWriter, pod string, query url.Values) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasPrefix(pod, "true-2") {
			io.WriteString(w, second2+"5Z second copy\n")
			return
		}
		if (step > 1) != (query.Get("sinceTime") == "2026-01-01T00:00:01Z") && step < 5 || query.Has("tailLines") {
			t.Errorf("connection %d got %v", step, query)
		}
		switch step {
		case 1: // the connection drops in the middle of a line
			io.WriteString(w, second1+"1Z a\n"+second1+"2Z b\n"+second1+"3Z ha")
			w.(http.Flusher).Flush()
			step++
			panic(http.ErrAbortHandler)
		case 2: // the same second again, with another line at the same time as b, and one from before the first
			io.WriteString(w, second1+"05Z before\n"+second1+"1Z a\n"+second1+"2Z b\n"+second1+"2Z c\n"+second1+"3Z half\n")
		case 3: // nothing new
			io.WriteString(w, second1+"1Z a\n"+second1+"2Z b\n"+second1+"2Z c\n"+second1+"3Z half\n")
		case 4: // restarted, so first the end of the run before
			if !query.Has("previous") {
				t.Errorf("does not read the previous run: %v", query)
			}
			io.WriteString(w, second1+"3Z half\n"+second1+"9Z last words\n")
		case 5:
			io.WriteString(w, second2+"1Z new run\n")
		default:
			io.WriteString(w, second2+"1Z new run\n")
			return
		}
		step++
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader, out := io.Pipe()
	defer reader.Close()
	var messages bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- client.AppLogs(ctx, "true", true, out, &messages)
		out.Close()
	}()

	lines := make(map[string]int)
	buffer := make([]byte, 1000)
	for len(lines) < 7 { // each write is a line
		n, err := reader.Read(buffer)
		if err != nil {
			t.Fatalf("ended early after %v: %v", lines, err)
		}
		lines[string(buffer[:n])]++
	}
	time.AfterFunc(5*time.Second, cancel) // time to repeat something
	rest, _ := io.ReadAll(reader)
	if err := <-done; err != nil {
		t.Errorf("Ctrl+C is an error: %v", err)
	}
	for _, want := range []string{"a\n", "b\n", "c\n", "half\n", "[1-ready] last words\n", "[1-ready] new run\n", "[2-ready] second copy\n"} {
		if lines[want] != 1 {
			t.Errorf("printed %q %d times", want, lines[want])
		}
	}
	if len(rest) > 0 {
		t.Errorf("printed too much: %s", rest)
	}
	for _, want := range []string{"is idle", "Waiting for a copy", "will keep trying", "Another copy has started"} {
		if strings.Count(messages.String(), want) != 1 {
			t.Errorf("message %q is not there once:\n%s", want, messages.String())
		}
	}
}

func TestFollowLogsWithoutPreviousRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pod := copyOf("true", "true-1", "ready")
	client := newLogsClient(t, func() []corev1.Pod {
		pod.Status.ContainerStatuses[0].RestartCount++ // from 1 on the first check
		return []corev1.Pod{pod}
	}, func(w http.ResponseWriter, _ string, query url.Values) {
		if query.Has("previous") {
			http.Error(w, "no such file", http.StatusInternalServerError)
			return
		}
		io.WriteString(w, "2026-01-01T00:00:01Z a\n")
		if query.Has("sinceTime") { // the new run, which is readable
			io.WriteString(w, "2026-01-01T00:00:02Z b\n")
			cancel()
		}
	})
	var messages bytes.Buffer
	if err := client.AppLogs(ctx, "true", true, io.Discard, &messages); err != nil || !errors.Is(ctx.Err(), context.Canceled) {
		t.Errorf("never got to the new run: %v, %v", err, ctx.Err())
	}
}

type closedWriter struct{}

func (closedWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestFollowLogsStopsWithoutReader(t *testing.T) {
	client := newLogsClient(t, func() []corev1.Pod { return []corev1.Pod{copyOf("true", "true-1", "ready")} }, func(w http.ResponseWriter, _ string, _ url.Values) {
		io.WriteString(w, "2026-01-01T00:00:01Z a\n")
	})
	if err := client.AppLogs(t.Context(), "true", true, closedWriter{}, io.Discard); err == nil || !strings.Contains(err.Error(), "broken pipe") {
		t.Errorf("got %v", err)
	}
}

func TestFollowLogsStopsWithoutReaderOfPreviousRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pod := copyOf("true", "true-1", "ready")
	checks, tries := 0, 0
	client := newLogsClient(t, func() []corev1.Pod {
		if checks++; checks == 2 {
			pod.Status.ContainerStatuses[0].RestartCount = 1
		}
		return []corev1.Pod{pod}
	}, func(w http.ResponseWriter, _ string, query url.Values) {
		if !query.Has("previous") { // both runs are silent, but for the last words of the first
			return
		}
		if tries++; tries == 1 {
			http.Error(w, "connection reset", http.StatusInternalServerError)
			return
		}
		io.WriteString(w, "2026-01-01T00:00:01Z last words\n")
	})
	if err := client.AppLogs(ctx, "true", true, closedWriter{}, io.Discard); err == nil || !strings.Contains(err.Error(), "broken pipe") {
		t.Errorf("got %v", err)
	}
}

func TestFollowLogsStopsWhenAppIsReplaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		first := deployedApp(t, testApp, "true-1", "true-1", "True", "")
		second := first.DeepCopy()
		second.SetUID("newer")
		client, clientset := newSecretClient(nil)
		oldCopy, newCopy := copyOf("true", "true-1", "ready"), copyOf("true", "true-1", "recovered")
		newCopy.Labels[appUIDLabel] = "newer"
		clientset.Tracker().Add(&oldCopy)
		clientset.Tracker().Add(&newCopy)
		checks := 0
		client.dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("get", "services", func(ktesting.Action) (bool, runtime.Object, error) {
			if checks++; checks == 1 {
				return true, first, nil
			}
			return true, second, nil
		})
		var messages bytes.Buffer
		if err := client.AppLogs(ctx, "true", true, io.Discard, &messages); err != nil || ctx.Err() != nil {
			t.Errorf("does not end by itself: %v, %v", err, ctx.Err())
		}
		// The fake cluster answers every request for logs with this line
		if got := messages.String(); strings.Count(got, "App true was deleted") != 1 || strings.Count(got, "fake logs") != 1 {
			t.Errorf("got messages:\n%s", got)
		}
	})
}
