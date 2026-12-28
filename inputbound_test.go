package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"testing"
	"time"
)

// The input bound leaves room for each image, whatever the spelling of its key
// in the JSON: the node reads the decoded key.
func TestImageCountedHoweverSpelled(t *testing.T) {
	const imageTokens = 1000 // what one URL image's tokens come to in this test
	spec := &PoolSpec{Models: map[string]*ModelSpec{"m": {Sell: Price{In: 1, Out: 100}, PassThrough: true}}}
	g, srv, tok, id, b, _ := metGW(t, spec, 1_000_000, 0, func(w http.ResponseWriter, raw []byte) {
		// Read the request as the node does: a JSON decoder, so any spelling.
		var req struct {
			Messages []struct {
				Content []struct {
					Type     string `json:"type"`
					ImageURL any    `json:"image_url"`
				} `json:"content"`
			} `json:"messages"`
		}
		in := 10
		if json.Unmarshal(raw, &req) == nil && len(req.Messages) == 1 && len(req.Messages[0].Content) == 1 &&
			req.Messages[0].Content[0].Type == "image_url" && req.Messages[0].Content[0].ImageURL != nil {
			in = imageTokens // the model saw the image
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Bitllm-Peer", "12D3p")
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":`+
			jsonNum(in)+`,"completion_tokens":1}}`)
	})
	// One paid request; returns what the buyer was charged and the work line.
	send := func(body string) (charged int64, w Work) {
		t.Helper()
		n0 := workLines(t, g.workPath)
		before := b.Balance(id)
		post(t, srv, tok, body)
		ws := waitWork(t, g.workPath, n0+1)
		return before - b.Balance(id), ws[len(ws)-1]
	}
	const want = imageTokens*1 + 1*100 // Price{In: 1, Out: 100} micro-USD

	plain := `{"model":"m","max_tokens":50,"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/cat.png"}}]}]}`
	charged, w := send(plain)
	if charged != want || w.In != imageTokens {
		t.Fatalf("plain image key: charged %d, work in %d; want %d, %d (setup)", charged, w.In, want, imageTokens)
	}

	// The same request, with the letter a written as \u0061 in both the type and
	// the key: valid JSON, decoded by the node to the very same image request.
	escaped := `{"model":"m","max_tokens":50,"messages":[{"role":"user","content":[{"type":"im\u0061ge_url","im\u0061ge_url":{"url":"https://example.com/cat.png"}}]}]}`
	charged, w = send(escaped)
	if charged != want || w.In != imageTokens {
		t.Fatalf("escaped image key: charged %d, work in %d; the node reported %d input tokens, want %d, %d",
			charged, w.In, imageTokens, want, imageTokens)
	}
}

func jsonNum(n int) string { b, _ := json.Marshal(n); return string(b) }

func workLines(t *testing.T, path string) int {
	t.Helper()
	raw, _ := os.ReadFile(path)
	n := 0
	for _, c := range raw {
		if c == '\n' {
			n++
		}
	}
	return n
}

func waitWork(t *testing.T, path string, want int) []Work {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ws, _ := ReadWork(path, time.Time{}, time.Now().Add(time.Hour))
		if len(ws) >= want {
			return ws
		}
		time.Sleep(5 * time.Millisecond)
	}
	ws, _ := ReadWork(path, time.Time{}, time.Now().Add(time.Hour))
	t.Fatalf("work log has %d lines, want %d", len(ws), want)
	return nil
}

func TestPlainLetters(t *testing.T) {
	for in, want := range map[string]string{
		`{"im\u0061ge":1}`:   `{"image":1}`,
		`{"\u0072ol\u0065"}`: `{"role"}`,
		`"a\\u0061"`:         `"a\\u0061"`, // an escaped backslash, then text
		`"\u00e9\u0022"`:     `"\u00e9\u0022"`,
		`"\u00`:              `"\u00`,
		`"\u0061`:            `"a`,
		`\u00\`:              `\u00\`,
	} {
		if got := string(plainLetters([]byte(in))); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}
