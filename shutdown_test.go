package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A stream that outlives the grace period is cut off, and its deferred
// accounting runs before stop returns.
func TestStopWaitsForAccounting(t *testing.T) {
	var live liveRequests
	var charged atomic.Bool
	srv := httptest.NewServer(live.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			time.Sleep(50 * time.Millisecond)
			charged.Store(true)
		}()
		io.WriteString(w, "data: x\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := live.stop(srv.Config, 50*time.Millisecond, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if !charged.Load() {
		t.Fatal("stop returned before the running request did its accounting")
	}
}

// A request that never ends does not hold the stop forever, and is reported.
func TestStopGivesUp(t *testing.T) {
	var live liveRequests
	release := make(chan struct{})
	srv := httptest.NewServer(live.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		<-release
	})))
	defer srv.Close()
	defer close(release)
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := live.stop(srv.Config, 20*time.Millisecond, 50*time.Millisecond); err == nil {
		t.Fatal("a request that did not end was not reported")
	}
}
