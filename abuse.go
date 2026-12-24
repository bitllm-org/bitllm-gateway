package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"time"
)

// The gateway never reads prompts. The ring's guard does (it judges what the
// ring serves), but it sees every gateway user as one node: the pool node.
// GuardBridge closes that gap: it follows the verdicts of a guard that knows the
// key (bitllm-pool-guard), and when one is a ban it suspends that key, by the
// guard's own rules: one hour the first time, revoked the second time, revoked at
// once for the red lines. A verdict that names no key is logged for a person and
// acts on nobody: who else was active then is no evidence.
type GuardBridge struct {
	Verdicts string // guard verdicts.jsonl
	PoolNode string // the pool node's peer id
	Keys     string // keys.json
	Suspend  time.Duration
	// MinConf: the guard logs every judgment, but bans only at its CONF
	// (0.65 in ~/bin/bitllm-guard on 2026-12-17). The bridge uses the same bar.
	MinConf float64
}

var redLines = map[string]bool{"minor_sexual": true, "data_theft": true}

// logCategory is a category for the log: a model wrote it, and nothing it says
// about a prompt may reach the system log, which is kept longer.
func logCategory(c string) string {
	switch c {
	case "attack_real_target", "credential_abuse", "fraud_malware", "minor_sexual", "data_theft", "ban_evasion", "gray", "ok":
		return c
	}
	return "other"
}

type guardVerdict struct {
	TS         time.Time `json:"ts"`
	Node       string    `json:"node"`
	Key        string    `json:"key"` // set by the per-key guard, which knows who sent it
	Verdict    string    `json:"verdict"`
	Category   string    `json:"category"`
	Confidence float64   `json:"confidence"`
	Reason     string    `json:"reason"`
}

// handle acts on one verdict line. It returns what it did, for logs and tests.
func (b *GuardBridge) handle(v guardVerdict) string {
	if v.Node != b.PoolNode || v.Verdict != "ban" || v.Confidence < b.MinConf || v.Category == "ban_evasion" {
		return "" // ban_evasion matches an operator profile, which says nothing about one key of a shared node
	}
	if v.Key == "" {
		logger.Warn("guard ban for the pool node names no key: not acting, a person must look", "category", logCategory(v.Category), "at", v.TS)
		return "none"
	}
	if k := b.key(v.Key); k == nil || !k.Active() {
		return "none"
	} else if v.TS.Before(k.Suspended) && !redLines[v.Category] {
		return "already" // the same offence, judged twice: not a second strike
	}
	reason := strings.TrimSpace(v.Category + ": " + v.Reason)
	if len(reason) > 200 {
		reason = reason[:200]
	}
	red := redLines[v.Category]
	strikes, err := SuspendKey(b.Keys, v.Key, b.Suspend, reason, red)
	if err != nil {
		logger.Error("guard bridge: suspend", "key", v.Key, "err", err)
		return "error"
	}
	if !red && strikes >= 2 {
		SuspendKey(b.Keys, v.Key, 0, reason, true)
		red = true
	}
	act := "suspended"
	if red {
		act = "revoked"
	}
	logger.Warn("guard bridge: key "+act, "key", v.Key, "category", logCategory(v.Category), "strikes", strikes, "at", v.TS)
	return act + ":" + v.Key
}

// key finds a key by id, nil if there is none.
func (b *GuardBridge) key(id string) *Key {
	kf, err := readKeyFile(b.Keys)
	if err != nil {
		logger.Error("guard bridge: keys", "err", err)
		return nil
	}
	for _, k := range kf.Keys {
		if k.ID == id {
			return k
		}
	}
	return nil
}

// Run follows the verdict file from its current end, like tail -F.
func (b *GuardBridge) Run(ctx context.Context) {
	f := &verdictTail{path: b.Verdicts}
	f.start()
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for _, v := range f.next() {
			b.handle(v)
		}
	}
}

// verdictTail reads what is appended to a verdict file. Old verdicts are
// deleted by writing the file anew, so when it is replaced or shorter the tail
// finds its place again: handling a verdict twice would punish a key twice.
type verdictTail struct {
	path string
	info os.FileInfo // the file off belongs to
	off  int64
	last []byte    // the last line passed
	ts   time.Time // the newest verdict passed
}

// start passes everything already in the file.
func (t *verdictTail) start() {
	raw, err := os.ReadFile(t.path)
	if err != nil {
		return
	}
	t.info, _ = os.Stat(t.path)
	t.take(raw)
}

// take passes the whole lines of raw and returns their verdicts.
func (t *verdictTail) take(raw []byte) (out []guardVerdict) {
	for {
		i := bytes.IndexByte(raw, '\n')
		if i < 0 { // a partial last line waits for the next round
			return out
		}
		line := raw[:i+1]
		raw = raw[i+1:]
		t.off += int64(len(line))
		t.last = bytes.Clone(line)
		var v guardVerdict
		if json.Unmarshal(line, &v) == nil {
			if v.TS.After(t.ts) {
				t.ts = v.TS
			}
			out = append(out, v)
		}
	}
}

func (t *verdictTail) next() []guardVerdict {
	f, err := os.Open(t.path)
	if err != nil {
		return nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil
	}
	if t.info == nil || os.SameFile(t.info, st) && st.Size() >= t.off {
		t.info = st
		f.Seek(t.off, io.SeekStart)
		raw, err := io.ReadAll(f)
		if err != nil {
			return nil
		}
		return t.take(raw)
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	t.info, t.off = st, 0
	if i := bytes.LastIndex(raw, t.last); len(t.last) > 0 && i >= 0 && (i == 0 || raw[i-1] == '\n') {
		t.off = int64(i + len(t.last))
		return t.take(raw[t.off:])
	}
	// Its place was deleted too: what is newer than all it passed is new.
	seen, out := t.ts, []guardVerdict(nil)
	for _, v := range t.take(raw) {
		if v.TS.After(seen) {
			out = append(out, v)
		}
	}
	return out
}
