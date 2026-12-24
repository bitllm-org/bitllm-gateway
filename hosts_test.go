package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// hostNet is the pool's node on a network of hosts, each of which answers the
// pool as its status says, and the public probe's results.
type hostNet struct {
	mu      sync.Mutex
	shown   map[string][]string // model -> nodes
	status  map[string]int      // node -> what it answers the pool
	asked   map[string]int
	largest float64 // max_tokens
	g       *Gateway
	f       *fixture
}

func newHostNet(t *testing.T, probe string, sp *PoolSpec) *hostNet {
	n := &hostNet{shown: map[string][]string{}, status: map[string]int{}, asked: map[string]int{}}
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.mu.Lock()
		defer n.mu.Unlock()
		if r.URL.Path == "/v1/models" {
			data := []any{}
			for m, ps := range n.shown {
				e := map[string]any{"id": m, "object": "model"}
				if r.URL.Query().Get("peers") == "1" {
					e["peers"] = ps
				}
				data = append(data, e)
			}
			json.NewEncoder(w).Encode(map[string]any{"data": data})
			return
		}
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		peer := r.Header.Get("X-Bitllm-Ask-Peer")
		n.asked[peer]++
		if v, _ := req["max_tokens"].(float64); v > n.largest {
			n.largest = v
		}
		if s := n.status[peer]; s != 200 {
			w.WriteHeader(s)
			io.WriteString(w, `{"error":{"message":"all peers refused"}}`)
			return
		}
		w.Header().Set("X-Bitllm-Peer", peer)
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`)
	}))
	t.Cleanup(node.Close)
	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, probe) }))
	t.Cleanup(public.Close)
	n.f = newFixture(t, Config{}, NewProbes(public.URL, time.Minute))
	n.g = n.f.gw
	n.g.cfg.Upstream, _ = url.Parse(node.URL)
	n.g.proxy = NewGateway(n.g.cfg, nil, nil, nil).proxy
	n.g.billing, _ = newTestBilling(t, n.f.dir)
	n.g.billing.st.Balances[n.f.keyID] = 1_000_000
	n.g.setSpec(sp)
	return n
}

func (n *hostNet) set(node string, status int, models ...string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.status[node] = status
	for m, ps := range n.shown {
		kept := []string{}
		for _, p := range ps {
			if p != node {
				kept = append(kept, p)
			}
		}
		if n.shown[m] = kept; len(kept) == 0 {
			delete(n.shown, m)
		}
	}
	for _, m := range models {
		n.shown[m] = append(n.shown[m], node)
	}
}

func (n *hostNet) list(t *testing.T) string {
	resp, body := n.f.do("GET", "/v1/models", "", n.f.bearer())
	var doc struct{ Data []struct{ ID string } }
	if resp.StatusCode != 200 || json.Unmarshal([]byte(body), &doc) != nil {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	ids := []string{}
	for _, m := range doc.Data {
		ids = append(ids, m.ID)
	}
	return strings.Join(ids, " ")
}

func (n *hostNet) buy(model string) int {
	resp, _ := n.f.do("POST", chatURL, `{"model":"`+model+`","max_tokens":50,"messages":[{"role":"user","content":"hi"}]}`, n.f.bearer())
	return resp.StatusCode
}

func offered(offers ...*Offer) *PoolSpec {
	return withOffers(&PoolSpec{Trusted: []string{"RING"}, Models: map[string]*ModelSpec{
		"ds": {Free: true, NetModel: "ds", Peer: "RING", WeightsSHA256: "h", Brand: "ring", Sell: Price{In: 1, Out: 1}}}}, offers)
}

func offer(model, node string) *Offer {
	return &Offer{Model: model, Node: node, Brand: node, Price: Price{In: 1, Out: 1}, Checked: &HFWeights{Hash: "h"}}
}

const allFailed = `{"models":[{"id":"glm","probe":{"state":"failed"}},{"id":"ds","probe":{"state":"failed"}}]}`

// A host that serves only the pool is offered, whatever the public probe says.
func TestHostForThePoolAloneIsListed(t *testing.T) {
	n := newHostNet(t, allFailed, offered(offer("glm", "A")))
	n.set("A", 200, "glm")
	if got := n.list(t); got != "" {
		t.Fatalf("nothing known yet, the public probe decides: %q", got)
	}
	n.g.lookAtHosts(context.Background(), time.Now())
	if got := n.list(t); got != "glm" || n.buy("glm") != 200 {
		t.Fatalf("listed %q", got)
	}
	if n.largest != 50 || n.asked["A"] != 2 {
		t.Fatalf("asked %v, up to %v tokens", n.asked, n.largest)
	}
	n.g.lookAtHosts(context.Background(), time.Now())
	if n.asked["A"] != 2 {
		t.Fatal("asked again a minute after an answer")
	}
}

// A host that does not answer the pool is hidden and not routed to, though the
// public probe likes it, and comes back when it answers.
func TestHostThatFailsThePoolIsHidden(t *testing.T) {
	n := newHostNet(t, `{"models":[{"id":"glm","probe":{"state":"ok"}}]}`, offered(offer("glm", "A"), offer("glm", "B")))
	n.set("A", 502, "glm")
	n.set("B", 200, "glm")
	now := time.Now()
	n.g.lookAtHosts(context.Background(), now)
	if n.g.hosts.down("glm@A") {
		t.Fatal("down after one failure")
	}
	n.g.lookAtHosts(context.Background(), now.Add(time.Minute))
	c, err := n.g.candidates("glm", ProviderPrefs{}, false)
	if err != nil || len(c) != 1 || c[0] != "glm@B" || n.list(t) != "glm" {
		t.Fatalf("candidates %v %v, listed %q", c, err, n.list(t))
	}
	n.set("B", 403, "glm")
	n.g.lookAtHosts(context.Background(), now.Add(40*time.Minute))
	n.g.lookAtHosts(context.Background(), now.Add(41*time.Minute))
	if got := n.list(t); got != "" || n.buy("glm") != 503 {
		t.Fatalf("both down, listed %q", got)
	}
	before := n.asked["A"]
	n.buy("glm")
	if n.asked["A"] != before {
		t.Fatal("a buyer was sent to a host that is down")
	}
	n.set("A", 200, "glm")
	n.g.lookAtHosts(context.Background(), now.Add(60*time.Minute))
	if n.list(t) != "glm" || n.buy("glm") != 200 {
		t.Fatal("still hidden after it answered")
	}
}

// Hosts that stopped selling, with or without withdrawing the offer, stay out.
func TestHostThatLeftStaysOut(t *testing.T) {
	probe := `{"models":[{"id":"glm","probe":{"state":"ok"}},{"id":"ds","probe":{"state":"ok"}}]}`
	n := newHostNet(t, probe, offered(offer("ds", "RING"), offer("glm", "STUDIO"), offer("glm", "GONE")))
	n.set("STUDIO", 200, "glm")
	n.set("RING", 200, "ds")
	n.set("GONE", 200, "glm")
	now := time.Now()
	n.g.lookAtHosts(context.Background(), now)
	if got := n.list(t); !strings.Contains(got, "ds") || !strings.Contains(got, "glm") {
		t.Fatalf("listed %q", got)
	}
	// RING and STUDIO stop; a stranger serves the same names; GONE withdraws.
	n.set("RING", 200)
	n.set("STUDIO", 200)
	n.set("STRANGER", 200, "ds", "glm")
	n.g.setSpec(offered(offer("ds", "RING"), offer("glm", "STUDIO")))
	asked := n.asked["RING"] + n.asked["STUDIO"]
	for i := range 3 {
		n.g.lookAtHosts(context.Background(), now.Add(time.Duration(i+1)*time.Minute))
	}
	if got := n.list(t); got != "" || n.buy("ds") != 503 || n.buy("glm") != 503 || n.buy("glm@GONE") != 400 {
		t.Fatalf("listed %q", got)
	}
	if n.asked["RING"]+n.asked["STUDIO"] != asked || n.asked["STRANGER"] != 0 {
		t.Fatalf("asked %v", n.asked)
	}
	n.set("STUDIO", 200, "glm") // it sells again
	n.g.lookAtHosts(context.Background(), now.Add(5*time.Minute))
	if got := n.list(t); got != "glm" {
		t.Fatalf("back, listed %q", got)
	}
}

// Buyers' requests: an answer stands for one of ours, a failure only makes us ask.
func TestBuyersRequestsAndHosts(t *testing.T) {
	n := newHostNet(t, allFailed, offered(offer("glm", "A")))
	n.set("A", 200, "glm")
	now := time.Now()
	n.g.lookAtHosts(context.Background(), now)
	n.set("A", 502, "glm")
	for range 20 {
		if n.buy("glm") == 200 {
			t.Fatal("502 sold")
		}
	}
	if up, known := n.g.hosts.up("glm@A", now); !up || !known {
		t.Fatal("a buyer took a host off the list")
	}
	own := n.asked["A"]
	n.g.lookAtHosts(context.Background(), now.Add(time.Minute))
	if n.asked["A"] != own {
		t.Fatal("asked again within five minutes")
	}
	n.g.lookAtHosts(context.Background(), now.Add(6*time.Minute))
	n.g.lookAtHosts(context.Background(), now.Add(7*time.Minute))
	if !n.g.hosts.down("glm@A") || n.asked["A"] != own+2 {
		t.Fatalf("asked %d times", n.asked["A"]-own)
	}
}

// The pool's own node being away says nothing about the hosts.
func TestPoolNodeAwayIsNoHostsFault(t *testing.T) {
	n := newHostNet(t, allFailed, offered(offer("glm", "A")))
	n.set("A", 200, "glm")
	now := time.Now()
	n.g.lookAtHosts(context.Background(), now)
	n.g.cfg.Upstream, _ = url.Parse("http://127.0.0.1:1")
	for i := range 5 {
		n.g.lookAtHosts(context.Background(), now.Add(time.Duration(i)*31*time.Minute))
	}
	if n.g.hosts.down("glm@A") {
		t.Fatal("down")
	}
}

func TestHostAsksPerDay(t *testing.T) {
	day := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	run := func(hosts int, each func(b *hostBook, name string, now time.Time)) (b *hostBook, most, total int) {
		b = &hostBook{}
		shown, count := map[string]bool{}, map[string]int{}
		for i := range hosts {
			shown[fmt.Sprint("m@", i)] = true
		}
		for now := day; now.Before(day.Add(24 * time.Hour)); now = now.Add(hostTick) {
			for _, name := range b.look(shown, now) {
				count[name]++
				total++
				most = max(most, count[name])
				each(b, name, now)
			}
			for name := range shown {
				b.failed(name) // a buyer whose every request fails
			}
		}
		return
	}
	end := day.Add(24*time.Hour - time.Minute)
	b, most, _ := run(1, func(b *hostBook, name string, now time.Time) { b.asked(name, now, nil) })
	if up, known := b.up("m@0", end); most > hostDaily || !up || !known {
		t.Errorf("a good host with a bad buyer: asked %d times, up %v %v", most, up, known)
	}
	b, most, _ = run(1, func(b *hostBook, name string, now time.Time) { b.asked(name, now, errors.New("x")) })
	if up, known := b.up("m@0", end); most > hostDaily || up || !known {
		t.Errorf("a dead host: asked %d times, up %v %v", most, up, known)
	}
	if _, _, total := run(60, func(b *hostBook, name string, now time.Time) { b.asked(name, now, nil) }); total != hostsDaily {
		t.Errorf("60 hosts: %d asks", total)
	}
	b, asks := &hostBook{}, 0
	for i := range 24 * 60 { // it leaves the network and comes back all day
		asks += len(b.look(map[string]bool{"m": i%3 == 0}, day.Add(time.Duration(i)*time.Minute)))
	}
	if asks != hostDaily {
		t.Errorf("a host that comes and goes: %d asks", asks)
	}
	if len(b.look(map[string]bool{"m": true}, day.Add(24*time.Hour))) != 1 {
		t.Error("no asks the next day")
	}
	b = &hostBook{}
	b.look(map[string]bool{"m": true}, day)
	b.asked("m", day, errHostBusy)
	if _, known := b.up("m", day); known {
		t.Error("busy says something")
	}
	if len(b.look(map[string]bool{"m": true}, day.Add(time.Minute))) != 0 || len(b.look(map[string]bool{"m": true}, day.Add(hostQuiet))) != 1 {
		t.Error("asks after busy")
	}
}
