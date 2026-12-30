package main

import (
	"bufio"
	"encoding/json"
	"os"
	"sync"
	"time"
)

// Work is one served request as the pool saw it: which provider (node) did
// it, how many tokens, and how fast, measured here and not taken from the
// provider. It is what a provider is paid from. No prompt, no text.
type Work struct {
	TS        time.Time `json:"ts"`
	Key       string    `json:"key,omitempty"` // key id (not the token), to find who sent what the guard flagged
	Model     string    `json:"model"`
	Provider  string    `json:"provider"` // node peer id from X-Bitllm-Peer; "" if the node did not say
	In        int64     `json:"in"`
	Cached    int64     `json:"cached,omitempty"` // part of In from the prefix cache
	Out       int64     `json:"out"`
	Estimated bool      `json:"estimated,omitempty"` // no usage in the response: tokens guessed from size
	Stream    bool      `json:"stream"`
	TTFTms    int64     `json:"ttft_ms,omitempty"` // request start to first generated text (streams only)
	DurMS     int64     `json:"dur_ms"`            // request start to last byte
	TokS      float64   `json:"tok_s,omitempty"`   // output tokens per second after the first token (streams only)
	Canceled  bool      `json:"canceled,omitempty"`
	// Price: what the buyer was charged per million tokens, on a pass-through
	// model. The provider is paid this, whatever it has changed its price to since.
	Price *Price `json:"price,omitempty"`
	// Pay: on the pool's own (non pass-through) models, the spec's pay per
	// lane when it was served, so a price change applies from then on only.
	Pay map[string]Price `json:"pay,omitempty"`
	// Lane: with Pay, the lane it earned by the fast bar of that moment. Lines
	// from before have none: today's bar decides.
	Lane string `json:"lane,omitempty"`
	// The part of the charge paid from the buyer's ETH: gwei, and what it was
	// worth in micro-USD then. On a pass-through model the provider is paid
	// that ETH, and only the rest in USDC.
	ETHGwei   int64 `json:"eth_gwei,omitempty"`
	ETHMicros int64 `json:"eth_usd_micros,omitempty"`
	// Charged: what the buyer was charged in micro-USD, ETH part included.
	// A provider is never paid more than it (nil on lines from before).
	Charged *int64 `json:"charged_micros,omitempty"`
	// Reported is what the node said, before In and Out were held to what they
	// can be, and TextBytes how much text the answer had.
	Reported  *TokenPair `json:"reported,omitempty"`
	TextBytes int64      `json:"text_bytes,omitempty"`
}

type TokenPair struct {
	In  int64 `json:"in"`
	Out int64 `json:"out"`
}

// measure fills the timing fields from a finished meter.
func (w *Work) measure(start time.Time, m *meter) {
	end := m.lastByte
	if end.IsZero() {
		end = time.Now()
	}
	w.DurMS = end.Sub(start).Milliseconds()
	if !m.firstToken.IsZero() {
		w.TTFTms = m.firstToken.Sub(start).Milliseconds()
		if gen := end.Sub(m.firstToken).Seconds(); gen > 0 && w.Out > 1 {
			w.TokS = float64(w.Out-1) / gen
		}
	}
}

// WorkLog appends Work lines to a file. Append-only: payouts are computed
// from it later, never edited in place.
type WorkLog struct {
	mu sync.Mutex
	f  *os.File
}

func OpenWorkLog(path string) (*WorkLog, error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &WorkLog{f: f}, nil
}

func (l *WorkLog) Add(w Work) {
	if l == nil {
		return
	}
	b, _ := json.Marshal(w)
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, err := l.f.Write(append(b, '\n')); err != nil {
		logger.Error("work log write failed", "err", err)
	}
}

func (l *WorkLog) Close() error {
	if l == nil {
		return nil
	}
	return l.f.Close()
}

// ReadWork returns the lines of a work log with from <= ts < to.
func ReadWork(path string, from, to time.Time) ([]Work, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Work
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var w Work
		if json.Unmarshal(sc.Bytes(), &w) != nil {
			continue
		}
		if !w.TS.Before(from) && w.TS.Before(to) {
			out = append(out, w)
		}
	}
	return out, sc.Err()
}
