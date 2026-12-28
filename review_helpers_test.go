package main

import (
	"io"
	"net/http"
	"strings"
)

func newZZ(f *fixture, body string) (int, string) {
	req, _ := http.NewRequest("POST", f.srv.URL+chatURL, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+f.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}
