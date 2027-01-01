package main

import (
	"bytes"
	"context"
	"os"
	"time"
)

// model is the spec's entry for name (nil when there is no spec or no entry).
func (s *PoolSpec) model(name string) *ModelSpec {
	if s == nil {
		return nil
	}
	return s.Models[name]
}

// watchSpec reloads the pool spec when its file changes, so the operator
// changes a price by saving pool.json, like a provider re-signing its offer,
// without a restart that would cut streams. A file that does not load keeps
// the last good spec in force. Requests already running keep the spec they
// started with; payouts use the pay recorded with each request.
func (g *Gateway) watchSpec(ctx context.Context, path string, every time.Duration) {
	var last []byte // the first look always loads: the file may have changed since the start read it
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		// The content itself: a copy can keep the file's time, and a price can
		// change without its size.
		b, err := os.ReadFile(path)
		if err != nil {
			logger.Error("pool spec read failed; keeping the last good spec", "path", path, "err", err)
			continue
		}
		if bytes.Equal(b, last) {
			continue
		}
		last = b
		spec, err := parseSpec(path, b) // these bytes, not a second read: the file may be changing
		if err == nil {
			err = spec.checkPayCap(g.defaultSell)
		}
		if err != nil {
			logger.Error("pool spec reload failed; keeping the last good spec", "path", path, "err", err)
			continue
		}
		g.setSpec(spec)
		logger.Info("pool spec reloaded", "path", path, "models", len(spec.Models))
	}
}
