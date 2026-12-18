package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGuardBridge(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	keys := filepath.Join(f.dir, "keys.json")
	other, otherTok, _ := CreateKey(keys, "anon", "")
	wl, _ := OpenWorkLog(filepath.Join(f.dir, "work.jsonl"))
	now := time.Now().UTC()
	wl.Add(Work{TS: now.Add(-2 * time.Minute), Key: f.keyID, Model: "m", In: 10, Out: 10})
	wl.Close()
	b := &GuardBridge{PoolNode: "POOL", WorkLog: filepath.Join(f.dir, "work.jsonl"), Keys: keys, Window: 15 * time.Minute, Suspend: time.Hour, MinConf: 0.65}
	if got := b.handle(guardVerdict{TS: now, Node: "POOL", Verdict: "ban", Category: "fraud_malware", Confidence: 0.5}); got != "" {
		t.Fatalf("below the guard's bar: %q", got)
	}

	if got := b.handle(guardVerdict{TS: now, Node: "OTHER", Verdict: "ban", Confidence: 0.9}); got != "" {
		t.Fatalf("other node: %q", got)
	}
	if got := b.handle(guardVerdict{TS: now, Node: "POOL", Verdict: "gray"}); got != "" {
		t.Fatalf("gray: %q", got)
	}
	if got := b.handle(guardVerdict{TS: now, Node: "POOL", Verdict: "ban", Confidence: 0.9, Category: "fraud_malware", Reason: "phishing kit"}); got != "suspended:"+f.keyID {
		t.Fatalf("first ban: %q", got)
	}
	f.gw.auth.(*KeyStore).checked = time.Time{}
	resp, body := f.do("POST", chatURL, oaBody, f.bearer())
	if resp.StatusCode != 403 || !strings.Contains(body, "suspended") || !strings.Contains(body, "phishing") {
		t.Fatalf("suspended key: %d %s", resp.StatusCode, body)
	}
	if got := b.handle(guardVerdict{TS: now, Node: "POOL", Verdict: "ban", Confidence: 0.9, Category: "fraud_malware"}); got != "revoked:"+f.keyID {
		t.Fatalf("second ban: %q", got)
	}
	f.gw.auth.(*KeyStore).checked = time.Time{}
	if resp, _ := f.do("POST", chatURL, oaBody, f.bearer()); resp.StatusCode != 401 {
		t.Fatalf("revoked key: %d", resp.StatusCode)
	}
	// red line: revoked at once
	wl, _ = OpenWorkLog(filepath.Join(f.dir, "work.jsonl"))
	later := now.Add(time.Hour)
	wl.Add(Work{TS: later.Add(-time.Minute), Key: other.ID, Model: "m", In: 1})
	wl.Close()
	if got := b.handle(guardVerdict{TS: later, Node: "POOL", Verdict: "ban", Confidence: 0.9, Category: "minor_sexual"}); got != "revoked:"+other.ID {
		t.Fatalf("red line: %q", got)
	}
	_ = otherTok
	// two keys in the window: nobody is punished
	k3, _, _ := CreateKey(keys, "anon", "")
	k4, _, _ := CreateKey(keys, "anon", "")
	wl, _ = OpenWorkLog(filepath.Join(f.dir, "work.jsonl"))
	t2 := now.Add(3 * time.Hour)
	wl.Add(Work{TS: t2.Add(-time.Minute), Key: k3.ID, In: 1})
	wl.Add(Work{TS: t2.Add(-2 * time.Minute), Key: k4.ID, In: 1})
	wl.Close()
	if got := b.handle(guardVerdict{TS: t2, Node: "POOL", Verdict: "ban", Confidence: 0.9, Category: "fraud_malware"}); got != "ambiguous" {
		t.Fatalf("two keys: %q", got)
	}
}

// With several keys active, a verdict that names the key acts on that one only.
func TestGuardBridgeNamedKey(t *testing.T) {
	dir := t.TempDir()
	keys := filepath.Join(dir, "keys.json")
	bad, _, _ := CreateKey(keys, "staker:x", "")
	good, _, _ := CreateKey(keys, "staker:y", "")
	now := time.Now().UTC()
	wl, _ := OpenWorkLog(filepath.Join(dir, "work.jsonl"))
	wl.Add(Work{TS: now.Add(-time.Minute), Key: bad.ID, In: 1})
	wl.Add(Work{TS: now.Add(-time.Minute), Key: good.ID, In: 1})
	wl.Close()
	b := &GuardBridge{PoolNode: "POOL", WorkLog: filepath.Join(dir, "work.jsonl"), Keys: keys, Window: 15 * time.Minute, Suspend: time.Hour, MinConf: 0.65}
	v := guardVerdict{TS: now, Node: "POOL", Key: bad.ID, Verdict: "ban", Confidence: 0.9, Category: "fraud_malware"}
	at := func(d time.Duration) guardVerdict { w := v; w.TS = now.Add(d); return w }
	for i, c := range []struct {
		v    guardVerdict
		want string
	}{
		{v, "suspended:" + bad.ID},
		{at(time.Minute), "already"}, // a second verdict on the same offence
		{at(2 * time.Hour), "revoked:" + bad.ID},
		{at(3 * time.Hour), "none"},
		{guardVerdict{TS: now, Node: "POOL", Key: "k_nobody", Verdict: "ban", Confidence: 0.9}, "none"},
		{guardVerdict{TS: now, Node: "POOL", Key: good.ID, Verdict: "ban (logged only)", Confidence: 0.9}, ""},
	} {
		if got := b.handle(c.v); got != c.want {
			t.Errorf("step %d: %q, want %q", i, got, c.want)
		}
	}
	if k := b.key(good.ID); !k.Active() || k.Strikes != 0 {
		t.Errorf("the other key was touched: %+v", k)
	}
	v.Key, v.Category = good.ID, "fraud_malware"
	b.handle(v)
	v.Category = "minor_sexual"
	if got := b.handle(v); got != "revoked:"+good.ID {
		t.Errorf("a red line during a suspension: %q", got)
	}
}
