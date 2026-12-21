package main

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"
)

// liveRequests counts the requests still running, so a stop can wait for the
// charge and the work line each one writes as it ends.
type liveRequests struct{ n atomic.Int64 }

func (l *liveRequests) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.n.Add(1)
		defer l.n.Add(-1)
		h.ServeHTTP(w, r)
	})
}

// stop gives running requests grace to finish, then cuts the rest off and
// waits up to settle for them to do their accounting. Without the cut, a
// stream longer than grace would die with the process: delivered, but neither
// charged to the buyer nor paid to the provider.
func (l *liveRequests) stop(srv *http.Server, grace, settle time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	if srv.Shutdown(ctx) == nil {
		return nil
	}
	srv.Close() // cancels the context of every request still running
	for end := time.Now().Add(settle); l.n.Load() > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			return fmt.Errorf("%d requests did not end, their usage is not recorded", l.n.Load())
		}
	}
	return nil
}
