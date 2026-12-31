package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// A world with one pool wallet: a transfer that settle signed can land while its
// nonce is free, also after it was dropped. One RPC at a time may be wrong or silent.
type wTx struct {
	n     int
	id    string // refund it was signed for, or whose fee was raised; "" = something else
	nonce uint64
	gross int64
	state string // live, landed, failed, dead
	hand  bool
	noted bool // hand: recorded with the gateway
}

type world struct {
	mu     sync.Mutex
	r      *failRig
	rnd    *rand.Rand
	nonce  uint64
	mem    map[int]bool // in the mempool
	txs    []*wTx
	pre    map[int]string
	units  map[string]int64
	gross  map[string]int64
	liar   int // 0 none, 1, 2
	next   int
	log    []string
	counts map[string]int
	hands  map[string]bool
}

func (w *world) say(f string, a ...any) { w.log = append(w.log, fmt.Sprintf(f, a...)) }

func txNo(tx string) int {
	n, _ := strconv.Atoi(strings.TrimLeft(strings.TrimPrefix(tx, "0x"), "0"))
	return n
}

func (w *world) lines() (out []journalEntry) {
	b, _ := os.ReadFile(journalPath(w.r.dir))
	for _, l := range strings.Split(string(b), "\n") {
		var e journalEntry
		if json.Unmarshal([]byte(l), &e) == nil && e.ID != "" {
			out = append(out, e)
		}
	}
	return
}

// sync takes up what settle signed since. Caller holds mu.
func (w *world) sync() {
	for _, e := range w.lines() {
		n := txNo(e.Tx)
		if e.Stage != "broadcast" || n == 0 || n >= 1000 || w.byNo(n) != nil || e.Nonce == nil {
			continue
		}
		x := &wTx{n: n, id: e.ID, nonce: *e.Nonce, gross: w.gross[e.ID], state: "live"}
		for _, o := range w.txs {
			if o.id == e.ID && o.state != "dead" && o.state != "failed" {
				w.r.t.Errorf("a new transfer for a refund whose earlier one is %s", o.state)
			}
		}
		w.txs = append(w.txs, x)
		w.mem[n] = true
		w.show(x, defaultChains[0].Token, "")
		if st := w.pre[n]; st != "" {
			w.land(x, st)
		}
	}
}

func (w *world) byNo(n int) *wTx {
	for _, x := range w.txs {
		if x.n == n {
			return x
		}
	}
	return nil
}

func (w *world) show(x *wTx, to, from string) {
	if from == "" {
		from = poolWallet
	}
	for _, n := range []*failNode{w.r.n1, w.r.n2} {
		n.set(func() {
			if n.txs == nil {
				n.txs, n.code = map[string]map[string]string{}, map[string]bool{}
			}
			n.txs[failTx(x.n)] = map[string]string{"hash": failTx(x.n), "from": from, "to": to, "nonce": fmt.Sprintf("0x%x", x.nonce), "value": "0x0", "input": "0x", "blockNumber": "0x64"}
		})
	}
}

func (w *world) land(x *wTx, status string) {
	if x.nonce != w.nonce || x.state != "live" {
		w.r.t.Fatalf("world: cannot land %+v at %d", x, w.nonce)
	}
	x.state = map[string]string{"0x1": "landed", "0x0": "failed"}[status]
	if x.id != "" {
		w.r.pays(x.n, failTo, w.units[x.id], false)
	}
	w.r.chain(x.n, status)
	w.nonce++
	for _, o := range w.txs {
		if !o.hand && o.state == "live" && o.nonce < w.nonce {
			o.state = "dead"
			delete(w.mem, o.n)
		}
	}
	delete(w.mem, x.n)
	w.counts["land"+status]++
}

func (w *world) proxy(i int, x *failNode) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, q *http.Request) {
		raw, _ := io.ReadAll(q.Body)
		var c struct {
			Method string
			Params []any
		}
		json.Unmarshal(raw, &c)
		w.mu.Lock()
		w.sync()
		lie := ""
		if w.liar == i {
			lie = []string{"", "", "busy", "null", "status", "nonce", "to", "late"}[w.rnd.Intn(8)]
		}
		nonce := w.nonce
		if c.Method == "eth_getTransactionCount" && c.Params[1] == "pending" {
			for n := range w.mem {
				if o := w.byNo(n); o.state == "live" && o.nonce == w.nonce {
					nonce = w.nonce + 1
				}
			}
		}
		w.mu.Unlock()
		switch {
		case lie == "busy":
			http.Error(rw, "busy", 503)
			return
		case lie == "null":
			io.WriteString(rw, `{"jsonrpc":"2.0","id":1,"result":null}`)
			return
		case c.Method == "eth_getTransactionCount":
			if lie == "nonce" {
				nonce--
			}
			fmt.Fprintf(rw, `{"jsonrpc":"2.0","id":1,"result":"0x%x"}`, nonce)
			return
		}
		q.Body = io.NopCloser(bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		x.ServeHTTP(rec, q)
		out := rec.Body.String()
		switch lie {
		case "status":
			out = strings.NewReplacer(`"status":"0x1"`, `"status":"0x0"`, `"status":"0x0"`, `"status":"0x1"`).Replace(out)
		case "to":
			out = strings.ReplaceAll(out, failTo[2:], ownrB[2:])
		case "nonce":
			out = strings.ReplaceAll(out, `"nonce":"0x`, `"nonce":"0x1`)
		}
		rw.WriteHeader(rec.Code)
		io.WriteString(rw, out)
	}))
	w.r.t.Cleanup(s.Close)
	return s
}

func newWorld(t *testing.T, seed int64) *world {
	w := &world{r: newFailRig(t), rnd: rand.New(rand.NewSource(seed)), nonce: 7, mem: map[int]bool{}, pre: map[int]string{}, units: map[string]int64{}, gross: map[string]int64{}, next: 1000, counts: map[string]int{}, hands: map[string]bool{}}
	r := w.r
	os.WriteFile(filepath.Join(r.dir, "address"), []byte(poolWallet), 0o600)
	s1, s2 := w.proxy(1, r.n1), w.proxy(2, r.n2)
	for i := range defaultChains {
		defaultChains[i].RPC, defaultChains[i].VerifyRPC = s1.URL, s2.URL
	}
	if seed%3 != 0 {
		r.b.mu.Lock()
		r.b.st.Balances["k2"] = []int64{3_000_000, 5_000_000}[seed%2]
		r.b.mu.Unlock()
		if _, err := r.b.RequestRefund("k2", "ethereum", failTo); err != nil {
			t.Fatal(err)
		}
	}
	for _, rf := range r.b.st.Refunds {
		w.units[rf.ID], w.gross[rf.ID] = rf.Units, rf.Units+rf.Fee
	}
	r.b.mu.Lock()
	r.b.saveErrLocked()
	r.b.mu.Unlock()
	r.open()
	p := filepath.Join(r.dir, "cast")
	b, _ := os.ReadFile(p)
	os.WriteFile(p, []byte(strings.NewReplacer(" mktx) ", " mktx) [ -e \"$N.mk\" ] && exit 1; ", " keccak|publish) ", " keccak|publish) [ $1 = publish ] && [ -e \"$N.pub\" ] && exit 1; ").Replace(string(b))), 0o755)
	return w
}

func (w *world) refunds() map[string]Refund {
	w.r.b.mu.Lock()
	defer w.r.b.mu.Unlock()
	m := map[string]Refund{}
	for _, rf := range w.r.b.st.Refunds {
		m[rf.ID] = *rf
	}
	return m
}

func (w *world) check(final bool) {
	w.mu.Lock()
	w.sync()
	defer w.mu.Unlock()
	w.r.b.mu.Lock()
	var back, moved, owed int64
	for _, v := range w.r.b.st.Balances {
		back += v
	}
	w.r.b.mu.Unlock()
	open := 0
	rfs := w.refunds()
	for id, g := range w.gross {
		owed += g
		rf, there := rfs[id]
		if there && rf.PaidTx == "" {
			open++
		}
		for _, x := range w.txs {
			if x.id == id && x.state == "live" && !x.hand && (!there || rf.PaidTx != "") {
				w.r.t.Errorf("refund is closed while transfer %d for it can still land", x.n)
			}
		}
	}
	for _, x := range w.txs {
		if x.state == "landed" {
			moved += x.gross
		}
	}
	if moved+back > owed || open == 0 && moved+back != owed {
		w.r.t.Errorf("money: sent %d + balance %d, owed %d, open %d", moved, back, owed, open)
	}
	if final && open > 0 {
		w.r.t.Errorf("STUCK: %d open", open)
	}
}

func (w *world) settle() {
	n := w.r.sent()
	w.mu.Lock()
	for i := n + 1; i <= n+3; i++ {
		w.pre[i] = ""
		w.r.n1.set(func() { delete(w.r.n1.status, failTx(i)) })
		w.r.n2.set(func() { delete(w.r.n2.status, failTx(i)) })
		os.Remove(filepath.Join(w.r.dir, "receipt."+failTx(i)))
		if st := []string{"", "", "", "0x1", "0x0"}[w.rnd.Intn(5)]; st != "" {
			w.pre[i] = st
			os.WriteFile(filepath.Join(w.r.dir, "receipt."+failTx(i)), []byte(map[string]string{"0x0": "0", "0x1": "1"}[st]), 0o600)
		}
	}
	w.mu.Unlock()
	settleCmd(append([]string{"-admin", w.r.admin.URL, "-refunds"}, w.r.args...))
	w.mu.Lock()
	w.sync()
	w.mu.Unlock()
	w.say("settle, sent %d->%d", n, w.r.sent())
}

// own: another transaction of the wallet with the next nonce; up = with x's payment.
func (w *world) own(x *wTx) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.next++
	o := &wTx{n: w.next, nonce: w.nonce, state: "live"}
	to := poolWallet
	if x != nil {
		o.id, o.gross, to = x.id, x.gross, defaultChains[0].Token
	}
	w.txs = append(w.txs, o)
	w.show(o, to, "")
	w.land(o, "0x1")
	w.say("own tx %d nonce %d speedup of %v", o.n, o.nonce, x)
}

func (w *world) live() (out []*wTx) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, x := range w.txs {
		if !x.hand && x.state == "live" && x.nonce == w.nonce {
			out = append(out, x)
		}
	}
	return
}

// taker of a transfer's nonce.
func (w *world) taker(tx string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if x := w.byNo(txNo(tx)); x != nil {
		for _, o := range w.txs {
			if o != x && !o.hand && o.nonce == x.nonce && (o.state == "landed" || o.state == "failed") {
				return failTx(o.n)
			}
		}
	}
	return ""
}

func (w *world) post(path string, m map[string]any) int {
	bill, _ := os.ReadFile(w.r.b.path)
	resends := 0
	for _, e := range w.lines() {
		if e.ID == m["id"] && e.Stage == "failed" && e.Evidence != "" {
			resends++
		}
	}
	c, msg := w.r.postAny("/admin/refunds/"+path, m)
	if resends > 0 && c == 200 {
		w.counts[fmt.Sprintf("%s ok after %d resends", path, resends)]++
	}
	w.say("%s %v: %d %s", path, m, c, strings.TrimSpace(msg))
	w.counts[fmt.Sprint(path, " ", c)]++
	if c == 200 && w.rnd.Intn(6) == 0 { // killed before the balance was saved
		os.WriteFile(w.r.b.path, bill, 0o600)
		w.r.open()
		w.say("  killed before the save")
		w.counts["killed"]++
		return 0
	}
	return c
}

func (w *world) hand(id string, pay bool) {
	if w.post("hand", map[string]any{"id": id}) == 409 {
		return
	}
	j, _ := readJournal(w.r.dir)
	h, _ := readHand(w.r.dir)
	if !byHand(h, j["refund:"+id]) || !pay {
		return
	}
	for _, x := range w.txs {
		if x.hand && x.id == id && !x.noted {
			return // paid already
		}
	}
	w.mu.Lock()
	w.next++
	x := &wTx{n: w.next, id: id, gross: w.gross[id], state: "landed", hand: true, nonce: 1}
	w.txs = append(w.txs, x)
	w.show(x, defaultChains[0].Token, "0x00000000000000000000000000000000000000cc")
	w.r.pays(x.n, failTo, w.units[id], false)
	w.mu.Unlock()
	w.say("paid by hand %d", x.n)
	w.paid(id, x)
}

func (w *world) paid(id string, x *wTx) {
	w.post("paid", map[string]any{"id": id, "tx": failTx(x.n)})
	for _, e := range w.lines() {
		if e.Stage == "sent" && txNo(e.Tx) == x.n {
			x.noted = true
		}
	}
}

func (w *world) unnoted(id string) *wTx {
	for _, x := range w.txs {
		if x.hand && !x.noted && x.id == id {
			return x
		}
	}
	return nil
}

func (w *world) step(ids []string) {
	id := ids[w.rnd.Intn(len(ids))]
	j, _ := readJournal(w.r.dir)
	e := j["refund:"+id]
	by := w.taker(e.Tx)
	if len(w.txs) > 0 && w.rnd.Intn(4) == 0 {
		by = failTx(w.txs[w.rnd.Intn(len(w.txs))].n)
	}
	w.liar = 0
	if w.rnd.Intn(4) == 0 {
		w.liar = 1 + w.rnd.Intn(2)
		w.say("liar %d", w.liar)
	}
	defer func() { w.liar = 0 }()
	jp := journalPath(w.r.dir)
	switch k := w.rnd.Intn(22); {
	case k < 5:
		w.settle()
	case k < 6: // cannot sign, sometimes killed before it could say so
		f := filepath.Join(w.r.dir, "n.mk")
		os.WriteFile(f, nil, 0o600)
		a, _ := os.ReadFile(jp)
		w.settle()
		os.Remove(f)
		if b, _ := os.ReadFile(jp); w.rnd.Intn(2) == 0 && len(b) > len(a) {
			if i := bytes.IndexByte(b[len(a):], '\n'); i > 0 && bytes.Contains(b[len(a):len(a)+i], []byte(`"intent"`)) {
				os.WriteFile(jp, b[:len(a)+i+1], 0o600)
				w.say("killed after intent")
			}
		}
	case k < 7:
		f := filepath.Join(w.r.dir, "n.pub")
		os.WriteFile(f, nil, 0o600)
		w.settle()
		os.Remove(f)
	case k < 9: // lands
		if l := w.live(); len(l) > 0 {
			x := l[w.rnd.Intn(len(l))]
			st := []string{"0x1", "0x0", "0x0"}[w.rnd.Intn(3)]
			w.mu.Lock()
			w.land(x, st)
			w.mu.Unlock()
			w.say("tx %d lands %s", x.n, st)
		}
	case k < 10:
		w.mu.Lock()
		clear(w.mem)
		w.mu.Unlock()
		w.say("mempool dropped all")
	case k < 13:
		if l := w.live(); len(l) > 0 {
			var x *wTx
			if w.rnd.Intn(4) == 0 {
				x = l[0]
			}
			w.own(x)
		}
	case k < 16:
		if e.Tx != "" {
			w.post("retry", map[string]any{"id": id, "tx": e.Tx, "replaced_by": by})
		}
	case k < 19:
		w.post("cancel", map[string]any{"id": id, "replaced_by": by})
	case k < 20:
		if by != "" {
			if x := w.byNo(txNo(by)); x != nil {
				w.paid(id, x)
			}
		}
	case k < 21:
		if w.rnd.Intn(2) == 0 {
			w.hand(id, w.rnd.Intn(2) == 0)
		} else if w.unnoted(id) == nil {
			w.post("hand", map[string]any{"id": id, "undo": true, "not_sent": true})
		}
	default: // a line as an older version wrote it, or a line twice
		b, _ := os.ReadFile(jp)
		ls := strings.Split(strings.TrimSpace(string(b)), "\n")
		if len(ls[0]) == 0 {
			return
		}
		var o journalEntry
		if json.Unmarshal([]byte(ls[len(ls)-1]), &o) != nil {
			return
		}
		if w.rnd.Intn(2) == 0 {
			o.Evidence = ""
			w.say("evidence stripped")
		}
		m, _ := json.Marshal(o)
		os.WriteFile(jp, []byte(strings.Join(append(ls, string(m)), "\n")+"\n"), 0o600)
		w.say("last line again: %s", m)
	}
}

func (w *world) finish(ids []string) {
	for range 14 {
		w.say("-- finish")
		for l := w.live(); len(l) > 0; l = w.live() {
			w.mu.Lock()
			w.land(l[0], "0x1")
			w.mu.Unlock()
		}
		rfs := w.refunds()
		open := 0
		for _, id := range ids {
			rf, ok := rfs[id]
			if !ok || rf.PaidTx != "" {
				continue
			}
			open++
			j, _ := readJournal(w.r.dir)
			h, _ := readHand(w.r.dir)
			e := j["refund:"+id]
			switch {
			case byHand(h, e):
				if x := w.unnoted(id); x != nil {
					w.paid(id, x)
				} else {
					w.post("hand", map[string]any{"id": id, "undo": true, "not_sent": true})
				}
			case e.Stage == "intent": // README: nothing went out, a person adds the line
				appendJournal(w.r.dir, journalEntry{Kind: "refund", ID: id, Stage: "failed", At: time.Now()})
			case e.Stage == "broadcast":
				x, by := w.byNo(txNo(e.Tx)), w.taker(e.Tx)
				if x.state == "landed" {
					break
				}
				if c := w.post("cancel", map[string]any{"id": id, "replaced_by": by}); c == 409 && w.post("retry", map[string]any{"id": id, "tx": e.Tx, "replaced_by": by}) == 409 && by != "" {
					w.paid(id, w.byNo(txNo(by)))
				}
			}
		}
		if open == 0 {
			break
		}
		w.settle()
		w.check(false)
	}
}

func TestRefundsRandomRefunds(t *testing.T) {
	from, _ := strconv.Atoi(os.Getenv("SEED"))
	total := map[string]int{}
	for s := from; s < from+40; s++ {
		t.Run(fmt.Sprint(s), func(t *testing.T) {
			w := newWorld(t, int64(s))
			var ids []string
			w.r.b.mu.Lock()
			for _, rf := range w.r.b.st.Refunds {
				ids = append(ids, rf.ID)
			}
			w.r.b.mu.Unlock()
			for i := 0; i < 45 && !t.Failed(); i++ {
				w.step(ids)
				w.check(false)
			}
			if !t.Failed() {
				w.finish(ids)
				w.check(true)
			}
			if t.Failed() {
				b, _ := os.ReadFile(journalPath(w.r.dir))
				t.Logf("%s\n%s", strings.Join(w.log, "\n"), b)
			}
			for k, v := range w.counts {
				total[k] += v
			}
		})
	}
	t.Log(total)
}
