package main

import (
	"io"
	"strings"
	"testing"
)

// oMLX sends one count under the names of both APIs. It is one count.
func TestUsageInBothShapes(t *testing.T) {
	const usage = `"usage":{"prompt_tokens":15,"input_tokens":15,"completion_tokens":32,"output_tokens":32,"total_tokens":47,"cache_read_input_tokens":0,"prompt_tokens_details":{"cached_tokens":13}}`
	for sse, body := range map[bool]string{
		false: `{"choices":[{"message":{"content":"Hi there!"}}],` + usage + `}`,
		true:  "data: {\"choices\":[{\"delta\":{\"content\":\"Hi there!\"}}]}\n\ndata: {\"choices\":[]," + usage + "}\n\ndata: [DONE]\n\n",
	} {
		m := newMeter(io.NopCloser(strings.NewReader(body)), sse, nil)
		io.Copy(io.Discard, m)
		m.Close()
		if in, out, _ := m.tokens(); in != 15 || out != 32 || m.cached != 13 {
			t.Errorf("sse %v: in %d out %d cached %d, want 15 32 13", sse, in, out, m.cached)
		}
	}
}
