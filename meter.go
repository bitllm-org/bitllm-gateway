package main

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"time"
)

// usageFields covers both API shapes: OpenAI (prompt/completion) and
// Anthropic (input/output plus the prompt-cache counts, which are input the
// model processed and so count against the cap).
type usageFields struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheCreation    int64 `json:"cache_creation_input_tokens"`
	CacheRead        int64 `json:"cache_read_input_tokens"`
	PromptDetails    *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// usageDoc matches a non-streamed response of either API, an OpenAI stream
// chunk and the Anthropic message_start / message_delta events.
type usageDoc struct {
	Usage   *usageFields `json:"usage"`
	Message *struct {
		Usage *usageFields `json:"usage"`
	} `json:"message"`
}

const (
	maxSSELine  = 8 << 20  // the most the node passes on; longer lines are skipped, not buffered
	maxJSONBody = 32 << 20 // non-streamed bodies past this are estimated
	maxReported = 1 << 32  // tokens

	// Text of a stream that was cut off, per token. Real answers have 1 to 5
	// characters a token, so the buyer is not charged for more than came.
	charsPerToken = 6
)

// meter reads a response body as it passes to the client and picks out the
// token counts. It never holds the stream back: Read returns whatever the
// upstream returned, and the meter only looks at a copy. For SSE it keeps at
// most one partial line; for JSON it keeps the body to parse it at the end.
type meter struct {
	body  io.ReadCloser
	sse   bool
	line  []byte
	skip  bool // inside an over-long line
	whole []byte
	bytes int64

	reported bool
	in, out  int64
	cached   int64 // part of in served from the prefix cache
	onClose  func(*meter)
	closed   bool

	firstToken time.Time // first SSE chunk that carries generated text
	textChunks int64     // SSE chunks that carry generated text: at least one token each
	text       textBytes // how much the model wrote, whatever the node reports
	seen       int64     // characters of text in the stream, as textBytes.add returns them
	final      bool      // the output count of a whole answer came, not just an opening one
	bodyIn     int64     // input estimate from the request size, for answers that report no usage
	lastByte   time.Time
	now        func() time.Time
}

// isEventStream: a media type means the same in upper and lower case.
func isEventStream(contentType string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "text/event-stream")
}

func newMeter(body io.ReadCloser, sse bool, onClose func(*meter)) *meter {
	return &meter{body: body, sse: sse, onClose: onClose, now: time.Now}
}

func (m *meter) Read(p []byte) (int, error) {
	n, err := m.body.Read(p)
	if n > 0 {
		m.lastByte = m.now()
		m.feed(p[:n])
	}
	return n, err
}

func (m *meter) Close() error {
	err := m.body.Close()
	if !m.closed {
		m.closed = true
		m.finish()
		if m.onClose != nil {
			m.onClose(m)
		}
	}
	return err
}

func (m *meter) feed(b []byte) {
	m.bytes += int64(len(b))
	if !m.sse {
		if len(m.whole)+len(b) <= maxJSONBody {
			m.whole = append(m.whole, b...)
		}
		return
	}
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			m.appendLine(b)
			return
		}
		m.appendLine(b[:i])
		if !m.skip {
			m.sseLine(m.line)
		}
		m.line, m.skip = m.line[:0], false
		b = b[i+1:]
	}
}

func (m *meter) appendLine(b []byte) {
	if m.skip {
		return
	}
	if len(m.line)+len(b) > maxSSELine {
		m.skip, m.line = true, m.line[:0]
		return
	}
	m.line = append(m.line, b...)
}

func (m *meter) sseLine(l []byte) {
	l = bytes.TrimSuffix(l, []byte("\r"))
	data, ok := bytes.CutPrefix(l, []byte("data:"))
	if ok && carriesText(data) {
		m.textChunks++
		if m.firstToken.IsZero() {
			m.firstToken = m.now()
		}
	}
	if ok {
		m.seen += m.text.add(data)
	}
	if !ok || !bytes.Contains(data, []byte(`"usage"`)) {
		return // cheap filter: most chunks are content deltas
	}
	m.parse(bytes.TrimSpace(data))
}

func (m *meter) parse(b []byte) {
	var d usageDoc
	if json.Unmarshal(b, &d) != nil {
		return
	}
	m.take(d.Usage)
	m.final = m.final || d.Usage != nil && max(d.Usage.CompletionTokens, d.Usage.OutputTokens) > 0
	if d.Message != nil {
		m.take(d.Message.Usage)
	}
}

// take keeps the largest count seen for each side. OpenAI sends usage once;
// Anthropic sends input in message_start and a cumulative output count in
// each message_delta, so the maximum is the final figure in both cases.
func (m *meter) take(u *usageFields) {
	if u == nil {
		return
	}
	m.reported = true
	cached := int64(0)
	if u.PromptDetails != nil {
		cached = u.PromptDetails.CachedTokens
	}
	// A count no answer has would overflow the sums below and the day's totals.
	for _, n := range []*int64{&u.PromptTokens, &u.CompletionTokens, &u.InputTokens, &u.OutputTokens, &u.CacheCreation, &u.CacheRead, &cached} {
		*n = min(max(*n, 0), maxReported)
	}
	// Some servers (oMLX) send the same counts under both APIs' names.
	m.in = max(m.in, u.PromptTokens, u.InputTokens+u.CacheCreation+u.CacheRead)
	m.out = max(m.out, u.CompletionTokens, u.OutputTokens)
	m.cached = max(m.cached, u.CacheRead, cached)
}

func (m *meter) finish() {
	if !m.sse && len(m.whole) > 0 {
		m.parse(m.whole)
		m.text.add(m.whole)
		m.whole = nil
	}
	if m.sse && len(m.line) > 0 && !m.skip {
		m.sseLine(m.line)
	}
}

// tokens returns what to charge. Reported usage is trusted, but never below
// what was seen: a stream the client cut before its usage chunk (or one that
// only carried Anthropic's opening output count) is charged its input from the
// request size, and its output from the text received: at least one token per
// text chunk, and one per charsPerToken, since a chunk may hold many tokens.
// Without any usage a non-streamed body is charged by size at four bytes per
// token, an overcount since the bytes include JSON framing.
func (m *meter) tokens() (in, out int64, estimated bool) {
	in, out = m.in, m.out
	if !m.reported {
		in, estimated = m.bodyIn, true
		if !m.sse {
			out = m.bytes / 4
		}
	}
	if in == 0 && m.bodyIn > 0 {
		in, estimated = m.bodyIn, true
	}
	if m.textChunks > out {
		out, estimated = m.textChunks, true
	}
	if n := m.seen / charsPerToken; !m.final && n > out {
		out, estimated = n, true
	}
	return in, out, estimated
}

// carriesText reports whether an SSE data payload holds generated text, so the
// first such chunk marks the time to first token. The role-only opening chunk
// (OpenAI) and message_start / ping events (Anthropic) do not count.
func carriesText(data []byte) bool {
	for _, k := range [][]byte{[]byte(`"content"`), []byte(`"text"`), []byte(`"reasoning_content"`), []byte(`"reasoning"`), []byte(`"thinking"`),
		// Tool calls: OpenAI streams arguments, Anthropic partial_json.
		[]byte(`"arguments"`), []byte(`"partial_json"`)} {
		for rest := data; ; {
			_, after, ok := bytes.Cut(rest, k)
			if !ok {
				break
			}
			rest = after
			// JSON may have spaces around the colon.
			v, ok := bytes.CutPrefix(bytes.TrimLeft(after, " \t\r\n"), []byte(":"))
			v = bytes.TrimLeft(v, " \t\r\n")
			if ok && len(v) > 1 && v[0] == '"' && v[1] != '"' {
				return true
			}
		}
	}
	return false
}
