package main

import (
	"context"
	"crypto/hmac"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// signupSeen remembers for a day which addresses got a key, also across a
// restart. What it keeps is an HMAC of the address and a time. A plain hash
// would not do: there are few enough addresses to try them all. The secret is
// in a file of its own, made on first use.
type signupSeen struct {
	path string // "" if nothing can be saved
	now  func() time.Time

	mu     sync.Mutex
	secret []byte
	at     map[string]time.Time // HMAC of the address -> when
	dirty  bool                 // the file is behind
	start  time.Time            // with its monotonic reading
	set    time.Duration        // how far the clock was set since start, at the last save
}

const signupEvery = 24 * time.Hour

// openSignupSeen never fails: without its files the limit still holds until
// the next restart, and the log says what is wrong.
func openSignupSeen(dir string, now func() time.Time) *signupSeen {
	s := &signupSeen{path: filepath.Join(dir, "signup-seen.json"), now: now, at: map[string]time.Time{}, start: now()}
	// A process that died while saving leaves its temporary file.
	left, _ := os.ReadDir(dir)
	for _, f := range left {
		if strings.HasPrefix(f.Name(), "signup-seen.json.tmp") {
			os.Remove(filepath.Join(dir, f.Name()))
		}
	}
	secret, made, err := openSignupSecret(filepath.Join(dir, "signup.secret"))
	if err != nil {
		logger.Error("signup: no usable secret: the one key per address and day is kept in memory only, and a restart forgets it", "err", err)
		os.Remove(s.path) // of no use without the secret, and nobody would tidy it
		s.path, s.secret = "", make([]byte, 32)
		crand.Read(s.secret)
		return s
	}
	s.secret = secret
	b, err := os.ReadFile(s.path)
	saved := map[string]int64{} // Unix nanoseconds
	if err == nil {
		err = json.Unmarshal(b, &saved)
	}
	if len(saved) > 0 && made {
		logger.Error("signup: the secret was missing and is a new one: who got a key in the last day can get another")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// The next save replaces the file: nothing in it matters after a day.
		logger.Error("signup: cannot read which addresses got a key today: starting without them", "path", s.path, "err", err)
		saved, s.dirty = nil, true
	}
	// Counted back from now, so that setting the clock later does not matter.
	start := now()
	for k, at := range saved {
		s.at[k] = start.Add(-start.Sub(time.Unix(0, at)))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forget()
	s.save()
	return s
}

func openSignupSecret(path string) (b []byte, made bool, err error) {
	b, err = os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		b, made = make([]byte, 32), true
		crand.Read(b)
		err = writeFileAtomic(path, b)
	}
	if err == nil && len(b) != 32 {
		err = fmt.Errorf("%s: want 32 bytes, have %d", path, len(b))
	}
	return b, made, err
}

// take notes that ip gets a key now. If it had one within a day it says how
// long it has to wait instead. undo is for a key that could not be made.
func (s *signupSeen) take(ip string) (wait time.Duration, undo func()) {
	m := hmac.New(sha256.New, s.secret)
	m.Write([]byte(ipBucket(ip)))
	k := hex.EncodeToString(m.Sum(nil))
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if at, ok := s.at[k]; ok && now.Sub(at) < signupEvery {
		return min(max(signupEvery-now.Sub(at), time.Second), signupEvery), nil
	}
	s.at[k], s.dirty = now, true
	s.save()
	return 0, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.at, k)
		s.dirty = true
		s.save()
	}
}

// forget drops what is a day old. Times taken by this process also hold when
// the clock is set. One from the file that is in the future was written while
// the clock was ahead, or this one is behind: it counts from now.
func (s *signupSeen) forget() {
	now := s.now()
	for k, at := range s.at {
		if now.Sub(at) >= signupEvery {
			delete(s.at, k)
			s.dirty = true
		} else if at.After(now) {
			s.at[k], s.dirty = now, true
		}
	}
}

func (s *signupSeen) save() {
	if s.path == "" || !s.dirty {
		return
	}
	now, saved := s.now(), make(map[string]int64, len(s.at))
	for k, at := range s.at {
		saved[k] = now.UnixNano() - int64(now.Sub(at)) // by the clock as it is set now
	}
	if err := writeJSONAtomic(s.path, saved); err != nil {
		logger.Error("signup: cannot save which addresses got a key today: a restart would forget them", "err", err)
		return
	}
	s.dirty, s.set = false, s.clockSet()
}

// tidy deletes old entries from the file too, whether or not anybody signs up.
func (s *signupSeen) tidy() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d := s.clockSet() - s.set; d > time.Second || d < -time.Second {
		s.dirty = true // the file has the times by the clock as it was
	}
	s.forget()
	s.save()
}

func (s *signupSeen) clockSet() time.Duration {
	now := s.now()
	return now.Round(0).Sub(s.start.Round(0)) - now.Sub(s.start)
}

func (s *signupSeen) keepTidy(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.tidy()
		}
	}
}
