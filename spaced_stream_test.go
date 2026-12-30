package main

import (
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A streamed answer is JSON like any other: a server that writes its chunks
// with a space after the colon (as Python's json.dumps does) still sends
// generated text, so the first chunk marks the time to first token and the
// provider that met the fast bar is paid the fast lane.
func TestPrettyStreamIsFast(t *testing.T) {
	content := strings.Repeat("word ", 40) // 200 bytes of answer text
	spec := &PoolSpec{Models: map[string]*ModelSpec{
		"m@12D3p": {
			NetModel: "m", Peer: "12D3p", Sell: Price{In: 1, Out: 100},
			Pay:    map[string]Price{laneFast: {In: 1, Out: 100}, laneEconomy: {In: 1, Out: 50}},
			Fast:   FastBar{MaxTTFTms: 5000, MinTokS: 0},
			Verify: "time",
		},
	}}
	g, srv, tok, _, _, _ := metGW(t, spec, 100_000_000, 1, func(w http.ResponseWriter, raw []byte) {
		time.Sleep(30 * time.Millisecond) // the first token comes well after the request began
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Bitllm-Peer", "12D3p")
		fl := w.(http.Flusher)
		// Valid JSON, one space after each colon.
		io.WriteString(w, "data: {\"choices\": [{\"delta\": {\"content\": \""+content+"\"}}]}\n\n")
		fl.Flush()
		time.Sleep(10 * time.Millisecond) // the answer goes on after its first chunk
		io.WriteString(w, "data: {\"choices\": [], \"usage\": {\"prompt_tokens\": 10, \"completion_tokens\": 100}}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
		fl.Flush()
	})
	n0 := workLines(t, g.workPath)
	code := post(t, srv, tok, `{"model":"m@12D3p","stream":true,"max_tokens":200,"messages":[{"role":"user","content":"hi"}]}`)
	ws := waitWork(t, g.workPath, n0+1)
	w := ws[len(ws)-1]
	if code != 200 || w.In != 10 || w.Out != 100 || !w.Stream {
		t.Fatalf("code %d, work %+v", code, w)
	}
	if w.TTFTms <= 0 || w.TokS <= 0 {
		t.Fatalf("no time to first token for a stream whose chunks have a space after the colon: %+v", w)
	}
	st := BuildStatement(spec, ws[n0:], time.Now().Add(time.Hour), map[string]string{}, map[string][2]string{"12D3p": {"0xpay", ""}}, nil)
	line, ok := find(st, "12D3p", statusPaid)
	want := (10.0 + 100.0*100.0) / 1e6 // fast lane: $1/M in, $100/M out
	if !ok || line.Lane != laneFast || math.Abs(line.USD-want) > 1e-12 {
		t.Fatalf("a stream that met the fast bar is paid the economy lane: %+v (want %s, $%v)", st.Lines, laneFast, want)
	}
}
