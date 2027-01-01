package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var s7text = strings.Repeat("<b>a</b>&", 1000) // 9000 bytes; 5000 of them are < > &

func s7bodies(extra string) map[string]string {
	return map[string]string{
		"/v1/chat/completions": `{"model":"m","max_tokens":100` + extra + `,"messages":[{"role":"user","content":"` + s7text + `"}]}`,
		"/v1/messages":         `{"model":"m","max_tokens":100` + extra + `,"messages":[{"role":"user","content":"` + s7text + `"}]}`,
		"/v1/completions":      `{"model":"m","max_tokens":100` + extra + `,"prompt":"` + s7text + `"}`,
	}
}

func s7post(t *testing.T, srv *httptest.Server, tok, path, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func s7ok(w http.ResponseWriter, raw []byte) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{"choices":[{"message":{"content":"hello"}}],"usage":{"prompt_tokens":3000,"completion_tokens":5}}`)
}

func s7nousage(w http.ResponseWriter, raw []byte) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{"choices":[{"message":{"content":"hello"}}]}`)
}

// "n":1 is the API default: a free request with it must be admitted like the same one without.
func TestS7FreeSameWithN(t *testing.T) {
	for path, plain := range s7bodies("") {
		withN := s7bodies(`,"n":1`)[path]
		_, srv, tok, _, _, _ := metGW(t, &PoolSpec{Models: map[string]*ModelSpec{"m": {Free: true}}}, 0, 6000, s7ok)
		c1, m1 := s7post(t, srv, tok, path, plain)
		_, srv2, tok2, _, _, _ := metGW(t, &PoolSpec{Models: map[string]*ModelSpec{"m": {Free: true}}}, 0, 6000, s7ok)
		c2, m2 := s7post(t, srv2, tok2, path, withN)
		if c1 != 200 || c2 != 200 {
			t.Errorf("%s, 6000 free tokens, %d bytes: without n %d %.150s\n with n:1 %d %.250s", path, len(plain), c1, m1, c2, m2)
		}
	}
}

// The answer reports no usage: the input charged is the estimate, and "n":1 must not multiply it.
func TestS7ChargeSameWithN(t *testing.T) {
	for path, plain := range s7bodies("") {
		var got [2]int64
		for i, body := range []string{plain, s7bodies(`,"n":1`)[path]} {
			_, srv, tok, id, b, _ := metGW(t, &PoolSpec{Models: map[string]*ModelSpec{"m": {Sell: Price{In: 1, Out: 1}, PassThrough: true}}}, 1_000_000, 0, s7nousage)
			if c, m := s7post(t, srv, tok, path, body); c != 200 {
				t.Fatalf("%d %s", c, m)
			}
			time.Sleep(300 * time.Millisecond)
			got[i] = 1_000_000 - b.Balance(id)
		}
		if got[1] > got[0]+10 {
			t.Errorf("%s: charged %d without n, %d with n:1", path, got[0], got[1])
		}
	}
}

// A balance that covers the request without "n" covers it with "n":1.
func TestS7BalanceSameWithN(t *testing.T) {
	for path, plain := range s7bodies("") {
		var code [2]int
		for i, body := range []string{plain, s7bodies(`,"n":1`)[path]} {
			_, srv, tok, _, _, _ := metGW(t, &PoolSpec{Models: map[string]*ModelSpec{"m": {Sell: Price{In: 1, Out: 1}, PassThrough: true}}}, 12_000, 0, s7ok)
			code[i], _ = s7post(t, srv, tok, path, body)
		}
		if code[0] != 200 || code[1] != 200 {
			t.Errorf("%s: %d without n, %d with n:1", path, code[0], code[1])
		}
	}
}
