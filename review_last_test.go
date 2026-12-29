package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Every mix of (block copy ok, pending copy ok, no block time, confirmed once, age).
func TestLastETHDup(t *testing.T) {
	for _, reorg := range []bool{false, true} {
		for _, know := range []bool{false, true} {
			for _, noTime := range []bool{false, true} {
				for _, was := range []bool{false, true} {
					for _, age := range []time.Duration{time.Minute, 23 * time.Hour, 25 * time.Hour, 31 * 24 * time.Hour} {
						name := fmt.Sprintf("reorg=%v know=%v noTime=%v was=%v age=%v", reorg, know, noTime, was, age)
						base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
						now := base
						fail := false
						main := &bhNode{head: 100, txs: map[uint64][]ethTx{}, ts: map[uint64]uint64{}, know: true}
						ver := &bhNode{head: 110, txs: main.txs, ts: map[uint64]uint64{}, know: know}
						ms := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							raw, _ := io.ReadAll(r.Body)
							if fail && strings.Contains(string(raw), "eth_getBalance") {
								w.WriteHeader(500)
								return
							}
							r.Body = io.NopCloser(strings.NewReader(string(raw)))
							main.serve(w, r)
						}))
						vs := httptest.NewServer(http.HandlerFunc(ver.serve))
						b := ethBilling(t, ms.URL)
						c := b.chains["ethereum"]
						c.VerifyRPC = vs.URL
						b.chains["ethereum"] = c
						b.now = func() time.Time { return now }
						b.SetETHPrice(2000, base)
						if err := b.scanETH(t.Context(), c); err != nil {
							t.Fatal(err)
						}
						inv, err := b.NewInvoice("k", "ethereum", 10, "ETH")
						if err != nil {
							t.Fatal(err)
						}
						cur := b.st.Cursor["ethereum:eth"]
						blk := cur + 1
						tx := ethTx{Hash: "0xPay", From: "0xbuyer", To: testPayTo, Value: fmt.Sprintf("0x%x", inv.Units*1e9), BlockNumber: fmt.Sprintf("0x%x", blk)}
						main.txs[blk] = []ethTx{tx}
						if !noTime {
							ver.ts[blk] = uint64(base.Add(time.Minute).Unix())
						}
						main.head = blk + c.Confirmations
						old := tx
						if reorg {
							old.BlockNumber = fmt.Sprintf("0x%x", blk-1)
						}
						b.st.Pending = append(b.st.Pending, pendingLog{Chain: "ethereum:eth", Log: old.asLog(), Since: base, Confirmed: was})
						now = base.Add(age)
						fail = true
						for i := 0; i < 3; i++ {
							b.scanETH(t.Context(), c)
						}
						fail = false
						b.scanETH(t.Context(), c)
						b.scanETH(t.Context(), c)
						credited := inv.Units - int64(float64(inv.Units)*0.01+0.5)
						switch {
						case know && !noTime:
							if b.st.ETH["k"] != credited || len(b.st.Pending) != 0 {
								t.Errorf("%s: eth %d want %d pending %+v", name, b.st.ETH["k"], credited, b.st.Pending)
							}
						default:
							lim := 24 * time.Hour
							if was {
								lim = 30 * 24 * time.Hour
							}
							wait := know || age <= lim
							if b.st.ETH["k"] != 0 || (len(b.st.Pending) == 1) != wait || len(b.st.Pending) > 1 {
								t.Errorf("%s: eth %d pending %+v unmatched %+v", name, b.st.ETH["k"], b.st.Pending, b.st.Unmatched)
							} else if wait {
								p := b.st.Pending[0]
								if p.Log.BlockNumber != tx.BlockNumber || p.Confirmed != (was || know) || !know && !p.Since.Equal(base) {
									t.Errorf("%s: kept %+v", name, p)
								}
							}
						}
						ms.Close()
						vs.Close()
					}
				}
			}
		}
	}
}

// Free first model busy, the partner streams: free tokens are back during the
// stream; the client then leaves, or the stream ends.
func TestLastPartnerStream(t *testing.T) {
	for _, other := range []bool{false, true} {
		for _, cancel := range []bool{false, true} {
			for _, bal := range []int64{100_000_000, 15_000} {
				for _, order := range []string{`"ring","partner","last"`, `"partner","last"`} {
					hold := make(chan struct{})
					spec := &PoolSpec{Models: map[string]*ModelSpec{
						"ring":    {Free: true, Sell: Price{In: 1, Out: 2}},
						"partner": {Sell: Price{In: 10, Out: 10}, PassThrough: true},
						"last":    {Free: true, Sell: Price{In: 20, Out: 20}},
					}, Routes: map[string][]string{"ds": {"ring", "partner", "last"}}}
					g, srv, tok, id, b, _ := metGW(t, spec, bal, 2_000_000, func(w http.ResponseWriter, raw []byte) {
						var m struct{ Model string }
						json.Unmarshal(raw, &m)
						if m.Model != "partner" {
							w.WriteHeader(503)
							io.WriteString(w, `{"error":"busy"}`)
							return
						}
						w.Header().Set("Content-Type", "text/event-stream")
						io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello there\"}}]}\n\n")
						w.(http.Flusher).Flush()
						<-hold
						io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n")
					})
					ctx, stop := context.WithCancel(t.Context())
					req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"ds","provider":{"order":[`+order+`]},"stream":true,"max_tokens":1000,"messages":[{"role":"user","content":"hi"}]}`))
					req.Header.Set("Authorization", "Bearer "+tok)
					resp, err := http.DefaultClient.Do(req)
					if err != nil || resp.StatusCode != 200 {
						t.Fatal(err, resp)
					}
					io.ReadFull(resp.Body, make([]byte, 10))
					g.mu.Lock()
					if n := len(g.resv); n != 0 {
						t.Errorf("free tokens still reserved: %v", g.resv)
					}
					g.mu.Unlock()
					var want int64
					if other { // another request of this key reserves meanwhile: must survive
						want = g.reserveMore(id, "ip:x", 2_000_000, 777)
					}
					if cancel {
						stop()
						time.Sleep(50 * time.Millisecond)
					}
					close(hold)
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					ws := waitWork(t, g.workPath, 1)
					time.Sleep(30 * time.Millisecond)
					stop()
					g.mu.Lock()
					if g.resv[id] != want || g.resv[poolResv] != want {
						t.Errorf("reservations %v want %d", g.resv, want)
					}
					g.mu.Unlock()
					spent := bal - b.Balance(id)
					if w := (ws[0].In + ws[0].Out) * 10; spent != w || w == 0 || !cancel && w != 250 {
						t.Errorf("cancel=%v spent %d want %d %+v", cancel, spent, w, ws[0])
					}
					if f := g.ipUsage.Today(freeKey(id)).Total(); f != 0 {
						t.Errorf("free used %d", f)
					}
					if len(b.holds) != 0 {
						t.Errorf("holds %v", b.holds)
					}
				}
			}
		}
	}
}

func TestLastNullModel(t *testing.T) {
	for _, s := range []string{`{"models":{"m":null}}`, `{"models":{"m":null},"routes":{"r":["m"]}}`, `{"Models":{"a":{"pass_through":true,"price_usd_per_m":{"in":1,"out":1}},"m":null}}`} {
		p := filepath.Join(t.TempDir(), "p.json")
		os.WriteFile(p, []byte(s), 0o600)
		if _, err := LoadSpec(p); err == nil {
			t.Error("no error", s)
		}
	}
}
