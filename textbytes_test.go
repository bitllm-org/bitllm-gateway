package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func metered(sse, tools bool, body string) *meter {
	m := newMeter(io.NopCloser(strings.NewReader(body)), sse, nil)
	m.text.tools = tools
	io.Copy(io.Discard, m)
	m.Close()
	return m
}

func quoted(s string) string { b, _ := json.Marshal(s); return string(b) }

// The most tokens a text can be is one a byte: digits with spaces, rare
// characters and emoji come to that. No shape of an answer may count for less,
// and no way to write it down for more.
func TestEveryByteOfTextCounts(t *testing.T) {
	const args = `{"city": "Zürich", "days": [1, 2, 3], "note": "a \"b\" \\ c"}`
	for _, text := range []string{"Hi", "7, 3, 5, 0", "龘靐㐀𠀀", "🦊👨‍👩‍👧", "tab\tline\n\"quote\" \\ <b>&", "Привет ปัญญา"} {
		ascii := `"`
		for _, u := range []rune(text) { // as Python's json.dumps writes it
			if u > 0xffff {
				ascii += fmt.Sprintf(`\u%04x\u%04x`, 0xd800+(u-0x10000)>>10, 0xdc00+(u-0x10000)&0x3ff)
			} else {
				ascii += fmt.Sprintf(`\u%04x`, u)
			}
		}
		for _, q := range []string{quoted(text), ascii + `"`} {
			for name, body := range map[string]string{
				"content":           `{"choices":[{"message":{"role":"assistant","content":` + q + `}}]}`,
				"spaces":            `{ "choices" : [ { "message" : { "content" : ` + q + ` } } ] }`,
				"parts":             `{"choices":[{"message":{"content":[{"type":"text","text":` + q + `}]}}]}`,
				"completions":       `{"choices":[{"index":0,"text":` + q + `}]}`,
				"reasoning":         `{"choices":[{"message":{"content":null,"reasoning":` + q + `}}]}`,
				"reasoning_content": `{"choices":[{"message":{"content":"","reasoning_content":` + q + `}}]}`,
				"reasoning_details": `{"choices":[{"message":{"reasoning_details":[{"type":"reasoning.text","text":` + q + `}]}}]}`,
				"thinking":          `{"content":[{"type":"thinking","thinking":` + q + `,"signature":"x"}]}`,
				"messages":          `{"content":[{"type":"text","text":` + q + `}]}`,
			} {
				if got := metered(false, false, body).text.n; got != int64(len(text)) {
					t.Errorf("%s of %q: %d bytes, want %d", name, body, got, len(text))
				}
			}
		}
	}
	for name, body := range map[string]string{
		"string":      `{"choices":[{"message":{"tool_calls":[{"index":0,"function":{"name":"f","arguments":` + quoted(args) + `}}]}}]}`,
		"no index":    `{"choices":[{"message":{"tool_calls":[{"function":{"arguments":` + quoted(args) + `,"name":"f"}}]}}]}`,
		"object":      `{"choices":[{"message":{"tool_calls":[{"function":{"name":"f","arguments":` + args + `}}]}}]}`,
		"old":         `{"choices":[{"message":{"function_call":{"name":"f","arguments":` + quoted(args) + `}}}]}`,
		"messages":    `{"content":[{"type":"tool_use","name":"f","input":` + args + `}]}`,
		"input_delta": `{"type":"content_block_start","content_block":{"type":"tool_use","name":"f","input":{}}} {"delta":{"type":"input_json_delta","partial_json":` + quoted(args) + `}}`,
	} {
		m := metered(false, true, body)
		if m.text.n < int64(len(args)+1) || m.text.n > int64(len(args)+1+len("{}")) || m.text.calls != 1 {
			t.Errorf("tool call, %s: %d bytes and %d calls, want %d and 1", name, m.text.n, m.text.calls, len(args)+1)
		}
	}
}

// Streams count alike however they are cut, and reach the buyer as they are.
func TestStreamedTextCounts(t *testing.T) {
	var b strings.Builder
	for i := range 100 {
		fmt.Fprintf(&b, "event: content_block_delta\r\ndata: {\"choices\":[{\"delta\":{\"content\":\"%d, \"}}]}\r\n\r\n", i%10)
	}
	b.WriteString("data: {\"choices\":[{\"delta\":\ndata: {\"content\":\"over two lines\"}}]}\n\ndata: [DONE]\n\n")
	for name, r := range map[string]io.Reader{"whole": strings.NewReader(b.String()), "byte by byte": iotest.OneByteReader(strings.NewReader(b.String()))} {
		m := newMeter(io.NopCloser(r), true, nil)
		if got, err := io.ReadAll(m); err != nil || string(got) != b.String() {
			t.Fatalf("%s: the buyer got something else (%v)", name, err)
		}
		m.Close()
		if m.text.n != 314 {
			t.Errorf("%s: %d bytes of text, want 314", name, m.text.n)
		}
	}
}

// The limit follows the text of an answer and nothing else in it.
func TestExtrasAreBounded(t *testing.T) {
	kb := func(piece string) string { return strings.Repeat(piece, 1024/len(piece)) }
	for name, tc := range map[string]struct {
		sse, tools bool
		body       string
		most       int64
	}{
		"padding no reader knows": {false, false, `{"pad":"` + kb("x") + `","choices":[{"message":{"content":"hi"}}]}`, 2 + 16},
		"comments":                {true, false, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n: " + kb("x") + "\n\n", 2 + 16},
		"colons in arguments":     {false, true, `{"choices":[{"message":{"tool_calls":[{"function":{"name":"f","arguments":"{` + kb(":") + `"}}]}}]}`, 1100 + 16 + 1024},
		"a call named many times": {true, true, strings.Repeat("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"a\"}}]}}]}\n\n", 500), 500 + 16 + 4096},
		"calls nobody asked for":  {true, false, strings.Repeat("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"a\"}}]}}]}\n\n", 500), 1024},
		"objects after arguments": {false, true, `{"a":[{"name":"f","arguments":"{}"},{"pad":[` + kb("1,") + `1]}]}`, 3 + 16 + 1024},
		"no text at all":          {false, false, `{"pad":"` + kb("x") + kb("x") + `"}`, 1024},
	} {
		if got := metered(tc.sse, tc.tools, tc.body).text.limit(); got > tc.most {
			t.Errorf("%s: limit %d, want at most %d", name, got, tc.most)
		}
	}
}

// Counting costs the same for every event and allocates nothing.
func TestCountingIsCheap(t *testing.T) {
	for name, piece := range map[string]string{"small objects": `{"":0},`, "deep": `[`, "calls": `{"name":"a"},`, "quotes": `"`, "keys": `"content":"",`, "arguments": `"arguments":{`, "escapes": `\u`, "text": `"text":"ab",`} {
		b := []byte(strings.Repeat(piece, (32<<20)/len(piece)))
		c := textBytes{tools: true}
		start := time.Now()
		allocs := testing.AllocsPerRun(1, func() { c.add(b) })
		took := time.Since(start) / 2
		t.Logf("%s: 32 MB in %v, %.0f allocations", name, took, allocs)
		if allocs > 0 || took > 5*time.Second {
			t.Errorf("%s: 32 MB took %v and %.0f allocations", name, took, allocs)
		}
	}
	event := []byte(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"a","arguments":"b"}}]}}]}`)
	c := textBytes{tools: true}
	if n := testing.AllocsPerRun(100_000, func() { c.add(event) }); n > 0 {
		t.Errorf("%v allocations an event", n)
	}
}

func TestToolsAreReadAsTheNodeDoes(t *testing.T) {
	for body, want := range map[string]bool{
		`{"tools":[{"type":"function"}],"tool\u017f":null}`: true,
		`{"tools":[{"type":"function"}],"TOOLS":[]}`:        true,
		`{"functions":[{"name":"f"}]}`:                      true,
		`{"TOOLS":[{"type":"function"}]}`:                   false,
		`{"tools":null}`:                                    false,
		`{"tools":[]}`:                                      false,
	} {
		if offersTools([]byte(body)) != want {
			t.Errorf("%s: want %v", body, want)
		}
	}
}

// No count a node reports, however large or negative, turns a total around.
func TestReportedCountsAreSane(t *testing.T) {
	const big = "9223372036854775807"
	for _, usage := range []string{
		`{"input_tokens":` + big + `,"cache_creation_input_tokens":` + big + `,"cache_read_input_tokens":` + big + `,"output_tokens":` + big + `}`,
		`{"prompt_tokens":` + big + `,"completion_tokens":` + big + `,"completion_tokens_details":{"reasoning_tokens":` + big + `},"prompt_tokens_details":{"cached_tokens":` + big + `}}`,
		`{"prompt_tokens":-` + big + `,"completion_tokens":-5,"prompt_tokens_details":{"cached_tokens":-7}}`,
	} {
		m := metered(false, false, `{"choices":[{"message":{"content":"hi"}}],"usage":`+usage+`}`)
		if in, out, _ := m.tokens(); in < 0 || out < 0 || m.cached < 0 || in > 3*maxReported || out > maxReported || m.cached > maxReported {
			t.Errorf("%s: in %d out %d cached %d", usage, in, out, m.cached)
		}
	}
}

// End to end: what is charged, and what the work log keeps.
func TestProviderReportIsBounded(t *testing.T) {
	spec := &PoolSpec{Models: map[string]*ModelSpec{"m@12D3p": {NetModel: "m", Peer: "12D3p", PassThrough: true, Sell: Price{In: 1, Out: 100}, Verify: "time"}}}
	answer := ""
	g, srv, tok, id, b, _ := metGW(t, spec, 100_000_000, 1, func(w http.ResponseWriter, raw []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Bitllm-Peer", "12D3p")
		io.WriteString(w, answer)
	})
	pad := strings.Repeat("x", 9000)
	const big = "9223372036854775807"
	for _, tc := range []struct {
		name, answer  string
		in, out, text int64
	}{
		{"honest", `{"choices":[{"message":{"content":"7, 3"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`, 10, 5, 4},
		{"padded", `{"pad":"` + pad + `","choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":10,"completion_tokens":7000}}`, 10, 18, 2},
		{"no text", `{"pad":"` + pad + `","usage":{"prompt_tokens":10,"completion_tokens":7000}}`, 10, 1024, 0},
		{"overflow", `{"pad":"` + pad + `","choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":10,"completion_tokens":` + big + `,"completion_tokens_details":{"reasoning_tokens":` + big + `}}}`, 10, 18, 2},
		{"negative", `{"choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":10,"completion_tokens":-` + big + `}}`, 10, 0, 2},
	} {
		answer = tc.answer
		before, day := b.Balance(id), g.usage.Today(id)
		post(t, srv, tok, `{"model":"m@12D3p","max_tokens":8000,"messages":[{"role":"user","content":"say hi"}]}`)
		time.Sleep(50 * time.Millisecond)
		raw, _ := os.ReadFile(g.workPath)
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		var w Work
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &w); err != nil {
			t.Fatal(err)
		}
		now := g.usage.Today(id)
		if w.In != tc.in || w.Out != tc.out || w.TextBytes != tc.text || w.Reported == nil || before-b.Balance(id) != tc.in+100*tc.out || now.Output-day.Output != tc.out {
			t.Errorf("%s: %+v (reported %+v), charged %d, day %+v", tc.name, w, w.Reported, before-b.Balance(id), now)
		}
	}
}

// paidAnswer sends one paid request and returns what the work log and the
// buyer's balance say of it.
func paidAnswer(t *testing.T, req, contentType string, h func(w http.ResponseWriter)) (w Work, charged int64) {
	t.Helper()
	spec := &PoolSpec{Models: map[string]*ModelSpec{"m@12D3p": {NetModel: "m", Peer: "12D3p", PassThrough: true, Sell: Price{In: 1, Out: 100}, Verify: "time"}}}
	g, srv, tok, id, b, _ := metGW(t, spec, 1_000_000_000, 1, func(w http.ResponseWriter, raw []byte) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("X-Bitllm-Peer", "12D3p")
		h(w)
	})
	before := b.Balance(id)
	post(t, srv, tok, req)
	for range 100 {
		if raw, _ := os.ReadFile(g.workPath); json.Unmarshal(bytes.TrimSpace(raw), &w) == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return w, before - b.Balance(id)
}

// End to end, honest answers are paid in full: tool calls, whose markup no text
// shows, a stream, one with a very long line, and one sent as gzip.
func TestHonestAnswersArePaidInFull(t *testing.T) {
	const plain = `{"model":"m@12D3p","max_tokens":100000,"messages":[{"role":"user","content":"hi"}]}`
	const tools = `{"model":"m@12D3p","max_tokens":100000,"tools":[{"type":"function","function":{"name":"f"}}],"messages":[{"role":"user","content":"hi"}]}`
	usage := func(n int) string { return fmt.Sprintf(`"usage":{"prompt_tokens":10,"completion_tokens":%d}`, n) }
	send := func(s string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { io.WriteString(w, s) }
	}
	var stream strings.Builder
	for i := range 500 {
		fmt.Fprintf(&stream, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"%d \"}}]}\n\n", i%10)
	}
	long := quoted(`{"content":"` + strings.Repeat("word ", 240_000) + `"}`)
	words := strings.Repeat("7 ", 20_000)
	for name, tc := range map[string]struct {
		req, contentType string
		out              int
		answer           func(http.ResponseWriter)
	}{
		"tool call": {tools, "application/json", 60, send(`{"choices":[{"message":{"content":null,"tool_calls":[{"id":"call_0","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}]}}],` + usage(60) + `}`)},
		"stream":    {plain, "text/event-stream", 1000, send(stream.String() + "data: {\"choices\":[]," + usage(1000) + "}\n\ndata: [DONE]\n\n")},
		"long line": {tools, "text/event-stream", 60_000, send(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"f","arguments":` + long + "}}]}}]}\n\ndata: {\"choices\":[]," + usage(60_000) + "}\n\ndata: [DONE]\n\n")},
		"gzip": {plain, "application/json", 40_000, func(w http.ResponseWriter) {
			w.Header().Set("Content-Encoding", "gzip")
			z := gzip.NewWriter(w)
			io.WriteString(z, `{"choices":[{"message":{"content":"`+words+`"}}],`+usage(40_000)+`}`)
			z.Close()
		}},
	} {
		w, charged := paidAnswer(t, tc.req, tc.contentType, tc.answer)
		if w.Out != int64(tc.out) || w.Reported == nil || w.Reported.Out != int64(tc.out) || charged != 10+100*int64(tc.out) {
			t.Errorf("%s: out %d of %d, %d bytes of text, charged %d", name, w.Out, tc.out, w.TextBytes, charged)
		}
	}
	// The same stream with a false count is held to its text.
	if w, _ := paidAnswer(t, plain, "text/event-stream", send(stream.String()+"data: {\"choices\":[],"+usage(90_000)+"}\n\n")); w.Out != 1000+hiddenPerAnswer {
		t.Errorf("a stream of 1000 bytes that claims 90000 tokens: %d", w.Out)
	}
}

// An answer that is paid less than its node reported leaves a line in the log.
func TestCutsAreLogged(t *testing.T) {
	for completion, want := range map[int]bool{18: false, 5000: true} {
		var b strings.Builder
		old := logger
		logger = slog.New(slog.NewTextHandler(&b, nil))
		paidAnswer(t, `{"model":"m@12D3p","max_tokens":8000,"messages":[{"role":"user","content":"hi"}]}`, "application/json", func(w http.ResponseWriter) {
			fmt.Fprintf(w, `{"pad":"%s","choices":[{"message":{"content":"42"}}],"usage":{"prompt_tokens":10,"completion_tokens":%d}}`, strings.Repeat("x", 9000), completion)
		})
		logger = old
		if strings.Contains(b.String(), "does not fit") != want {
			t.Errorf("%d tokens reported: log %q", completion, b.String())
		}
	}
}
