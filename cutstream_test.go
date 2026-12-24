package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func delta(field, text string) string {
	return fmt.Sprintf("data: {\"choices\":[{\"delta\":{%q:%s}}]}\n\n", field, quoted(text))
}

// A server may put many tokens into one event. A stream that is cut off has no
// count, so it is charged by its text, and never for more than came.
func TestCutStreamIsChargedByItsText(t *testing.T) {
	const sentence = "The keeper climbed the stairs again. " // 36 characters with "ee" as one
	twice := fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"reasoning\":%s,\"reasoning_content\":%s}}]}\n\n", quoted(sentence), quoted(sentence))
	opening := "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":9,\"output_tokens\":1}}}\n\n"
	for name, c := range map[string]struct {
		body string
		want int64
	}{
		"many tokens an event":       {strings.Repeat(delta("content", sentence), 30), 30 * 36 / 6},
		"one token an event":         {strings.Repeat(delta("content", "a"), 30), 30},
		"reasoning under two names":  {strings.Repeat(twice, 30), 30 * 36 / 6},
		"an indent is not text":      {strings.Repeat(delta("content", "\n"+strings.Repeat(" ", 60)+"}"), 30), 30},
		"nor is a line of dashes":    {strings.Repeat(delta("content", strings.Repeat("-", 60)), 30), 30},
		"characters, not bytes":      {strings.Repeat(delta("content", "ทะเลสวย"), 30), 30 * 7 / 6},
		"Anthropic, opening count":   {opening + strings.Repeat("data: {\"type\":\"content_block_delta\",\"delta\":{\"text\":"+quoted(sentence)+"}}\n\n", 30), 30 * 36 / 6},
		"a whole answer's own count": {strings.Repeat(delta("content", sentence), 3) + "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":5}}\n\n", 5},
		"a count in every event":     {"data: {\"choices\":[{\"delta\":{\"content\":" + quoted(sentence+sentence) + "}}],\"usage\":{\"completion_tokens\":11}}\n\n", 11},
	} {
		if _, out, _ := metered(true, false, c.body).tokens(); out != c.want {
			t.Errorf("%s: %d tokens, want %d", name, out, c.want)
		}
	}
}

// The same through the gateway, for a paying buyer (paidAnswer: input 1, output
// 100 micro-USD a token). TestDisconnectStillCounted has the hang-up itself.
func TestCutStreamCharge(t *testing.T) {
	cut := strings.Repeat(delta("content", strings.Repeat("abcdef", 10)), 20)
	for limit, want := range map[int]int64{1000: 200, 150: 150} { // never past the buyer's own limit
		w, charged := paidAnswer(t, fmt.Sprintf(`{"model":"m@12D3p","stream":true,"max_tokens":%d,"messages":[{"role":"user","content":"hi"}]}`, limit), "text/event-stream",
			func(w http.ResponseWriter) { io.WriteString(w, cut) })
		if w.Out != want || !w.Estimated || charged != w.In+100*want {
			t.Errorf("limit %d: 20 events of 60 characters: out %d, want %d, charged %d", limit, w.Out, want, charged)
		}
	}
}

// GET /billing names the price each model is charged at, as /v1/models does.
func TestBillingShowsEachModelsPrice(t *testing.T) {
	f := newFixture(t, Config{}, nil)
	f.gw.billing, _ = newTestBilling(t, f.dir)
	get := func() map[string]json.RawMessage {
		_, body := f.do("GET", "/billing", "", f.bearer())
		var doc map[string]json.RawMessage
		if err := json.Unmarshal([]byte(body), &doc); err != nil {
			t.Fatal(err, body)
		}
		return doc
	}
	if d := get(); d["price_usd_per_m"] == nil || d["model_prices_usd_per_m"] != nil {
		t.Fatalf("one price for every model: %s", d)
	}
	dear, cheap := Price{In: 0.5, Cached: 0.1, Out: 2}, Price{In: 0.3, Cached: 0.01, Out: 1.2}
	f.gw.setSpec(&PoolSpec{
		Models: map[string]*ModelSpec{"own": {}, "ds@A": {Sell: dear, PassThrough: true}, "ds@B": {Sell: cheap, PassThrough: true}},
		Routes: map[string][]string{"ds": {"ds@A", "ds@B"}},
	})
	d := get()
	var got map[string]Price
	json.Unmarshal(d["model_prices_usd_per_m"], &got)
	if len(got) != 2 || got["ds"] != cheap || got["own"] != f.gw.sellPrice("own") || got["own"].Out == 0 || d["price_usd_per_m"] != nil {
		t.Fatalf("prices: %v %s", got, d)
	}
}
