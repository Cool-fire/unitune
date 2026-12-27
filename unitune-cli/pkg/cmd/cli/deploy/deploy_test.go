package deploy

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWaitForURL(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests++; requests == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		http.Redirect(w, r, "http://127.0.0.1:1/elsewhere", http.StatusFound)
	}))
	defer server.Close()

	if err := waitForURL(t.Context(), server.URL); err != nil || requests != 2 {
		t.Errorf("got %v after %d requests, want an answer after 2", err, requests)
	}
}
