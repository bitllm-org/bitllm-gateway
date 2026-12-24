package main

import (
	"encoding/json"
	"unicode/utf16"
)

// The serving node reports the tokens a buyer pays for, and the gateway has no
// tokenizer of the model. But a token is at least a byte of text, so an answer
// has no more of them than the bytes of its text, and a few no text shows. The
// work log keeps both numbers.
type textBytes struct {
	n     int64 // text, reasoning, and names and arguments of tool calls, in UTF-8
	calls int64
	tools bool // the request offered tools
}

const (
	hiddenPerAnswer = 16   // ends of the answer and its reasoning, white space the server trims
	hiddenPerCall   = 1024 // the markup some models write around a call and each argument
	maxHiddenCalls  = 4096 // of that in one answer
	maxUnread       = 1024 // for an answer whose text is nowhere the gateway knows
)

const (
	other = iota
	text
	name
	arguments
)

// kindOf tells the names servers give what a model wrote.
func kindOf(key []byte) int {
	switch string(key) {
	case "content", "text", "refusal", "partial_json", "reasoning", "reasoning_content", "reasoning_text", "thinking", "thinking_content", "thought":
		return text
	case "name":
		return name
	case "arguments", "input":
		return arguments
	}
	return other
}

// limit is the most tokens the answer can be.
func (t *textBytes) limit() int64 {
	if t.n == 0 {
		return maxUnread
	}
	return t.n + hiddenPerAnswer + min(hiddenPerCall*t.calls, maxHiddenCalls)
}

// add counts the text in a piece of JSON, whole or not. One pass, no state kept.
// It returns the characters of the longest one (some servers send the same
// reasoning under two names), a repeated character once: a long indent or a
// line of dashes is a token or two.
func (t *textBytes) add(b []byte) (longest int64) {
	kind := other // of the key whose value comes
	object := 0   // depth inside arguments sent as an object, which count as they are
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case c == '"':
			from := i + 1
			size, short := int64(0), int64(0) // short: escapes like \n
			chars, last := int64(0), byte(0)
			for i++; i < len(b) && b[i] != '"'; i++ {
				if b[i] != last && b[i]&0xc0 != 0x80 { // not the rest of a UTF-8 character
					chars++
				}
				last = b[i]
				if b[i] != '\\' {
					size++
				} else if i++; i < len(b) && b[i] == 'u' {
					size += escaped(b[i+1 : min(i+5, len(b))])
					i += 4
				} else {
					size++
					short++
				}
			}
			if object > 0 {
				t.n += size + short + 2 // the model wrote the quotes and escapes too
				continue
			}
			end := min(i, len(b))
			next := i + 1
			for next < len(b) && (b[next] == ' ' || b[next] == '\t' || b[next] == '\n' || b[next] == '\r') {
				next++
			}
			if next < len(b) && b[next] == ':' {
				kind, i = kindOf(b[from:end]), next
			} else if kind == name && t.tools && size > 0 {
				t.n += size
				t.calls++
			} else if kind == text || kind == arguments {
				t.n += size
				longest = max(longest, chars)
			}
		case object > 0 || kind == arguments && (c == '{' || c == '['):
			t.n++
			if c == '{' || c == '[' {
				object++
			} else if c == '}' || c == ']' {
				object--
			}
		case c == ',' || c == '}':
			kind = other // its value is over
		}
	}
	return longest
}

// escaped is how many bytes of UTF-8 the character \uXXXX is, or half a pair is.
func escaped(hex []byte) int64 {
	var r rune
	for _, c := range hex {
		switch {
		case '0' <= c && c <= '9':
			r = r<<4 | rune(c-'0')
		case 'a' <= c|0x20 && c|0x20 <= 'f':
			r = r<<4 | rune(c|0x20-'a'+10)
		}
	}
	switch {
	case r < 0x80:
		return 1
	case r < 0x800, utf16.IsSurrogate(r):
		return 2
	}
	return 3
}

// offersTools reads the request as the node does: by exact names.
func offersTools(body []byte) bool {
	var req map[string]json.RawMessage
	json.Unmarshal(body, &req)
	some := func(k string) bool { return len(req[k]) > 2 && req[k][0] == '[' }
	return some("tools") || some("functions")
}
