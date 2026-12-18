package main

import (
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// holdRNG is a fixed, reproducible source for the randomized cases.
func holdRNG() *rand.Rand { return rand.New(rand.NewPCG(1, 2)) }

// holdSetBalances sets a key's two balances directly, as tests are allowed to.
func holdSetBalances(b *Billing, key string, usdc, eth int64) {
	b.mu.Lock()
	b.st.Balances[key] = usdc
	b.st.ETH[key] = eth
	b.mu.Unlock()
}

// holdState returns the raw USDC and ETH balances of a key.
func holdState(b *Billing, key string) (usdc, eth int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.st.Balances[key], b.st.ETH[key]
}

// holdHeld returns what is currently held for key and whether an entry exists.
func holdHeld(b *Billing, key string) (int64, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	h, ok := b.holds[key]
	return h, ok
}

// Many goroutines hold random amounts on one key at once. Their holds
// together can never exceed the balance, and Available never goes below zero.
func TestHoldConcurrentNeverOvercommits(t *testing.T) {
	b, _ := newTestBilling(t, t.TempDir())
	const key = "k1"
	const start = int64(100_000)
	holdSetBalances(b, key, start, 0)

	const workers, perWorker = 64, 8
	rng := holdRNG()
	wants := make([][]int64, workers)
	totalWant := int64(0)
	for i := range wants {
		wants[i] = make([]int64, perWorker)
		for j := range wants[i] {
			w := 1 + rng.Int64N(5000)
			wants[i][j] = w
			totalWant += w
		}
	}
	if totalWant <= start {
		t.Fatalf("test setup: total wants %d do not exceed balance %d", totalWant, start)
	}

	results := make([][]int64, workers)
	for i := range results {
		results[i] = make([]int64, perWorker)
	}
	errs := make(chan string, workers*perWorker)
	gate := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-gate
			for j, w := range wants[i] {
				h := b.Hold(key, w)
				if h < 0 || h > w {
					errs <- "Hold returned outside [0, want]"
				}
				results[i][j] = h
				if a := b.Available(key); a < 0 {
					errs <- "Available went below zero from holds alone"
				}
			}
		}(i)
	}
	close(gate)
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Error(msg)
	}

	var sum int64
	for _, row := range results {
		for _, h := range row {
			sum += h
		}
	}
	if sum > start {
		t.Fatalf("total held %d exceeds balance %d", sum, start)
	}
	// Since the wants sum above the balance, they must saturate it exactly:
	// the last partial hold takes whatever is left and later holds get 0.
	if sum != start {
		t.Fatalf("total held %d, want %d (wants sum %d, so the balance must saturate)", sum, start, totalWant)
	}
	held, ok := holdHeld(b, key)
	if !ok || held != start {
		t.Fatalf("holds[%s] = %d (present %v), want %d", key, held, ok, start)
	}
	if a := b.Available(key); a != 0 {
		t.Fatalf("Available %d, want 0", a)
	}

	for _, row := range results {
		for _, h := range row {
			b.Release(key, h)
		}
	}
	if _, ok := holdHeld(b, key); ok {
		t.Fatal("holds entry left behind after releasing everything")
	}
	if a := b.Available(key); a != start {
		t.Fatalf("Available after releasing all holds %d, want %d", a, start)
	}
}

// Holding and then releasing every hold returns Available to the exact
// balance and removes the key from b.holds.
func TestHoldReleaseRestoresAvailable(t *testing.T) {
	b, _ := newTestBilling(t, t.TempDir())
	cases := []struct {
		name  string
		bal   int64
		holds []int64
	}{
		{"single", 1_000, []int64{1_000}},
		{"partials", 10_000, []int64{4_000, 7_000, 100}},
		{"saturating", 500, []int64{200, 200, 200, 50, 0}},
		{"empty", 0, []int64{0, 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := "k_" + tc.name
			holdSetBalances(b, key, tc.bal, 0)
			var heldList []int64
			remaining := int64(0)
			for _, w := range tc.holds {
				got := b.Hold(key, w)
				want := min(w, max(int64(0), tc.bal-remaining))
				if got != want {
					t.Fatalf("Hold(%d) = %d, want %d (balance %d, remaining held %d)", w, got, want, tc.bal, remaining)
				}
				heldList = append(heldList, got)
				remaining += got
				if a, wantA := b.Available(key), tc.bal-remaining; a != wantA {
					t.Fatalf("Available %d, want %d", a, wantA)
				}
				h, ok := holdHeld(b, key)
				if remaining == 0 {
					if ok {
						t.Fatalf("holds[%s] = %d still present when nothing is held", key, h)
					}
				} else if !ok || h != remaining {
					t.Fatalf("holds[%s] = %d (present %v), want %d", key, h, ok, remaining)
				}
			}
			for i := len(heldList) - 1; i >= 0; i-- {
				b.Release(key, heldList[i])
				remaining -= heldList[i]
				if a, wantA := b.Available(key), tc.bal-remaining; a != wantA {
					t.Fatalf("after Release: Available %d, want %d", a, wantA)
				}
				h, ok := holdHeld(b, key)
				if remaining == 0 {
					if ok {
						t.Fatalf("holds[%s] = %d still present after final release", key, h)
					}
				} else if !ok || h != remaining {
					t.Fatalf("holds[%s] = %d (present %v), want %d", key, h, ok, remaining)
				}
			}
			if remaining != 0 {
				t.Fatalf("remaining held %d, want 0", remaining)
			}
			if a := b.Available(key); a != tc.bal {
				t.Fatalf("Available %d, want exact balance %d", a, tc.bal)
			}
			if _, ok := holdHeld(b, key); ok {
				t.Fatal("holds entry left behind")
			}
			b.Release(key, 999) // extra release changes nothing
			if a := b.Available(key); a != tc.bal {
				t.Fatalf("Available after extra release %d, want %d", a, tc.bal)
			}
		})
	}
}

// Releasing more than is held must not turn the excess into balance: Available
// ends at exactly the balance, never above it.
func TestHoldOverReleaseNoFreeMoney(t *testing.T) {
	b, _ := newTestBilling(t, t.TempDir())
	const key = "k"
	holdSetBalances(b, key, 1_000, 0)

	if h := b.Hold(key, 600); h != 600 {
		t.Fatalf("Hold 600 = %d", h)
	}
	if a := b.Available(key); a != 400 {
		t.Fatalf("Available %d, want 400", a)
	}
	b.Release(key, 5_000) // 4,400 more than held
	if a := b.Available(key); a != 1_000 {
		t.Fatalf("over-release minted money: Available %d, want 1000", a)
	}
	if _, ok := holdHeld(b, key); ok {
		t.Fatal("over-release left a holds entry")
	}
	b.Release(key, 5_000) // repeating it still mints nothing
	if a := b.Available(key); a != 1_000 {
		t.Fatalf("second over-release: Available %d, want 1000", a)
	}

	if h := b.Hold(key, 600); h != 600 {
		t.Fatalf("after over-release Hold 600 = %d", h)
	}
	if h := b.Hold(key, 500); h != 400 {
		t.Fatalf("second Hold 500 = %d, want the remaining 400", h)
	}
	if a := b.Available(key); a != 0 {
		t.Fatalf("Available %d, want 0", a)
	}
	b.Release(key, 10_000)
	if a := b.Available(key); a != 1_000 {
		t.Fatalf("Available after draining over-release %d, want 1000", a)
	}
	if h := b.Hold(key, 1_500); h != 1_000 {
		t.Fatalf("Hold 1500 = %d, want the whole 1000, not more", h)
	}

	// Release of zero/negative does nothing, and Release on an unheld key is safe.
	const other = "other"
	b.Release(other, 123)
	holdSetBalances(b, other, 300, 0)
	if a := b.Available(other); a != 300 {
		t.Fatalf("Available(other) %d, want 300", a)
	}
	if h := b.Hold(other, 100); h != 100 {
		t.Fatalf("Hold(other, 100) = %d", h)
	}
	b.Release(other, 0)
	b.Release(other, -50)
	if a := b.Available(other); a != 200 {
		t.Fatalf("zero/negative Release changed Available to %d, want 200", a)
	}
	b.Release(other, 100)
	if a := b.Available(other); a != 300 {
		t.Fatalf("Available(other) %d, want 300", a)
	}
}

// Parallel paid requests: Hold an estimate, Charge an actual cost no larger
// than the hold, then Release. The final balance is start minus the exact sum
// charged, and the balance never goes negative.
func TestHoldParallelPaidRequestsExactBalance(t *testing.T) {
	b, _ := newTestBilling(t, t.TempDir())
	const key = "k"
	const start = int64(200_000)
	holdSetBalances(b, key, start, 0)

	const workers, perWorker = 32, 10
	rng := holdRNG()
	wants := make([][]int64, workers)
	actuals := make([][]int64, workers)
	for i := range wants {
		wants[i] = make([]int64, perWorker)
		actuals[i] = make([]int64, perWorker)
		for j := range wants[i] {
			w := 500 + rng.Int64N(4501) // 500..5000 micro-USD
			wants[i][j] = w
			actuals[i][j] = 1 + rng.Int64N(w)
		}
	}

	var sumCharged, chargedN atomic.Int64
	gate := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-gate
			for j, w := range wants[i] {
				h := b.Hold(key, w)
				if h < 0 {
					t.Errorf("Hold returned negative %d", h)
					continue
				}
				if h == 0 {
					continue // no funds left: the request is refused
				}
				cost := min(actuals[i][j], h)
				g, m := b.Charge(key, cost)
				if g != 0 || m != 0 {
					t.Errorf("USDC-only charge took ETH: %d gwei, %d micros", g, m)
				}
				if bal := b.Balance(key); bal < 0 {
					t.Errorf("balance went negative: %d after charging %d", bal, cost)
				}
				sumCharged.Add(cost)
				chargedN.Add(1)
				b.Release(key, h)
			}
		}(i)
	}
	close(gate)
	wg.Wait()

	if chargedN.Load() == 0 {
		t.Fatal("no paid request was charged")
	}
	charged := sumCharged.Load()
	end := b.Balance(key)
	if want := start - charged; end != want {
		t.Fatalf("end balance %d, want start %d - sum charged %d = %d", end, start, charged, want)
	}
	if end < 0 {
		t.Fatalf("end balance negative: %d", end)
	}
	if charged > start {
		t.Fatalf("charged %d more than the starting balance %d", charged, start)
	}
	if a := b.Available(key); a != end {
		t.Fatalf("Available %d, want end balance %d (no holds left)", a, end)
	}
	if _, ok := holdHeld(b, key); ok {
		t.Fatal("a holds entry was left behind")
	}
}

// Charge spends USDC before ETH, the drop in valueLocked matches the charge
// up to whole-gwei rounding (at most ceil(price/1000) for one gwei rounded up,
// plus 1 micro-USD of floor slack), and the returned ethMicros is the USDC
// shortfall (capped by the ETH available).
func TestHoldChargeUSDCThenETH(t *testing.T) {
	b, _ := newTestBilling(t, t.TempDir())
	cases := []struct {
		name       string
		usdc, eth  int64
		price      float64
		stale      bool
		charge     int64
		wantValue  int64 // valueLocked before the charge
		wantGwei   int64 // returned by Charge, and drop in st.ETH
		wantMicros int64 // returned by Charge
		wantUSDC   int64
		wantETH    int64
		wantDrop   int64 // valueLocked before - after
	}{
		// $10 USDC + 5,000,000 gwei ($10 at $2000); $3 charge is all USDC.
		{"usdc covers", 10_000_000, 5_000_000, 2000, false, 3_000_000,
			20_000_000, 0, 0, 7_000_000, 5_000_000, 3_000_000},
		// $1 USDC + 5,000,000 gwei ($10); $3 charge: $1 USDC + 1,000,000 gwei ($2).
		{"split exact", 1_000_000, 5_000_000, 2000, false, 3_000_000,
			11_000_000, 1_000_000, 2_000_000, 0, 4_000_000, 3_000_000},
		// $1 USDC + 1,000,000 gwei ($2); $5 charge exhausts ETH and overdraws USDC by $2.
		{"eth exhausted overdraft", 1_000_000, 1_000_000, 2000, false, 5_000_000,
			3_000_000, 1_000_000, 2_000_000, -2_000_000, 0, 5_000_000},
		// At $1500 a gwei is 1.5 micro-USD. 1001 micros rounds up to 668 gwei = 1002 micros.
		{"rounding up p=1500", 0, 100_000, 1500, false, 1_001,
			150_000, 668, 1_001, 0, 99_332, 1_002},
		// At $20000 a gwei is 20 micro-USD: 1 micro costs the round-up to 1 gwei.
		{"large gwei price p=20000", 0, 10_000, 20000, false, 1,
			200_000, 1, 1, 0, 9_999, 20},
		// Stale price: ETH is worth nothing, is untouched, and USDC absorbs the rest.
		{"stale price skips ETH", 500_000, 1_000_000, 2000, true, 800_000,
			500_000, 0, 0, -300_000, 1_000_000, 800_000},
		// No price at all: the same as stale.
		{"no price", 0, 1_000_000, 0, false, 100,
			0, 0, 0, -100, 1_000_000, 100},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := "k_" + tc.name
			holdSetBalances(b, key, tc.usdc, tc.eth)
			if tc.stale {
				b.SetETHPrice(tc.price, b.now().Add(-ethPriceStale-time.Second))
			} else {
				b.SetETHPrice(tc.price, b.now())
			}
			price, priced := b.ethUSD()
			if tc.price > 0 && !tc.stale && !priced {
				t.Fatalf("price %v should be current", tc.price)
			}
			if tc.price == 0 || tc.stale {
				if priced {
					t.Fatalf("price %v at stale/zero should not be current", tc.price)
				}
			}
			before := b.Balance(key)
			if before != tc.wantValue {
				t.Fatalf("valueLocked before charge %d, want %d", before, tc.wantValue)
			}
			gotGwei, gotMicros := b.Charge(key, tc.charge)
			if gotGwei != tc.wantGwei || gotMicros != tc.wantMicros {
				t.Fatalf("Charge returned (%d gwei, %d micros), want (%d, %d)", gotGwei, gotMicros, tc.wantGwei, tc.wantMicros)
			}
			usdc, eth := holdState(b, key)
			if usdc != tc.wantUSDC || eth != tc.wantETH {
				t.Fatalf("state after Charge: USDC %d, ETH %d; want %d, %d", usdc, eth, tc.wantUSDC, tc.wantETH)
			}
			if dropped := tc.eth - eth; dropped != gotGwei {
				t.Fatalf("ETH fell by %d gwei, returned %d", dropped, gotGwei)
			}
			after := b.Balance(key)
			if after != tc.wantValue-tc.wantDrop {
				t.Fatalf("valueLocked after charge %d, want %d", after, tc.wantValue-tc.wantDrop)
			}
			if drop := before - after; drop != tc.wantDrop {
				t.Fatalf("valueLocked drop %d, want %d", drop, tc.wantDrop)
			}

			// The returned ethMicros must be the USDC shortfall, capped by the
			// value of the ETH there was.
			take := min(tc.charge, max(int64(0), tc.usdc))
			shortfall := tc.charge - take
			if priced && shortfall > 0 && tc.eth > 0 {
				wantMicros := shortfall
				if microsToGwei(shortfall, price) > tc.eth {
					wantMicros = min(shortfall, gweiToMicros(tc.eth, price))
				}
				if gotMicros != wantMicros {
					t.Fatalf("ethMicros %d does not match the USDC shortfall %d capped by ETH (%d)", gotMicros, shortfall, wantMicros)
				}
			} else if gotMicros != 0 {
				t.Fatalf("ethMicros %d without a usable ETH price/balance", gotMicros)
			}

			drop := before - after
			if priced {
				// microsToGwei rounds up to a whole gwei: one gwei is worth
				// price/1000 micro-USD, and gweiToMicros floors by at most 1.
				bound := int64(math.Ceil(price/1000)) + 1
				if drop < tc.charge || drop-tc.charge > bound {
					t.Fatalf("valueLocked drop %d differs from charge %d by %d, want within [0, %d]", drop, tc.charge, drop-tc.charge, bound)
				}
			} else if drop != tc.charge {
				t.Fatalf("without an ETH price, drop %d must equal charge %d", drop, tc.charge)
			}
		})
	}
}

// Converting micro-USD to gwei (rounded up) and back (rounded down) must never
// leave the user with less than they paid for: the round trip is >= m.
func TestHoldGweiMicrosRoundTripNeverFavorsUser(t *testing.T) {
	ms := []int64{1, 2, 3, 99, 999, 1_000, 1_001, 1_000_003, 9_876_543_211, 10_000_000_000}
	ps := []float64{500, 500.5, 999.99, 1000, 1234.5678, 1999.99, 2000, 4999.95, 19999.99, 20000}
	for _, m := range ms {
		for _, p := range ps {
			g := microsToGwei(m, p)
			if g <= 0 {
				t.Fatalf("microsToGwei(%d, %v) = %d, want > 0", m, p, g)
			}
			if got := gweiToMicros(g, p); got < m {
				t.Fatalf("round trip favors the user: gweiToMicros(microsToGwei(%d, %v), %v) = %d", m, p, p, got)
			}
		}
	}

	const maxMicros = int64(10_000_000_000)
	rng := holdRNG()
	for i := 0; i < 200_000; i++ {
		m := 1 + rng.Int64N(maxMicros)
		p := 500 + rng.Float64()*19500 // 500..20000 USD per ETH
		g := microsToGwei(m, p)
		if got := gweiToMicros(g, p); got < m {
			t.Fatalf("round trip favors the user: m=%d p=%v g=%d got=%d", m, p, g, got)
		}
	}
}

// Once a request takes a balance below zero, no further hold is handed out;
// only that one crossing request could make it negative.
func TestHoldNegativeBalanceOnlyCrossingRequest(t *testing.T) {
	b, _ := newTestBilling(t, t.TempDir())
	const key, other = "k", "other"
	holdSetBalances(b, key, 10_000, 0)
	holdSetBalances(b, other, 10_000, 0)

	if h := b.Hold(key, 10_000); h != 10_000 {
		t.Fatalf("Hold 10000 = %d", h)
	}
	b.Charge(key, 12_000) // the single request that crossed zero
	if bal := b.Balance(key); bal != -2_000 {
		t.Fatalf("balance after crossing charge %d, want -2000", bal)
	}
	if h := b.Hold(key, 1_000); h != 0 {
		t.Fatalf("Hold after crossing zero returned %d, want 0", h)
	}
	b.Release(key, 10_000)
	if a := b.Available(key); a != -2_000 {
		t.Fatalf("Available %d, want -2000", a)
	}
	if h := b.Hold(key, 1); h != 0 {
		t.Fatalf("Hold after release returned %d, want 0", h)
	}
	if h := b.Hold(key, 1_000_000); h != 0 {
		t.Fatalf("large Hold returned %d, want 0", h)
	}
	if _, ok := holdHeld(b, key); ok {
		t.Fatal("a hold was recorded on an overdrawn key")
	}
	if bal := b.Balance(key); bal != -2_000 {
		t.Fatalf("balance changed after refused holds: %d, want -2000", bal)
	}
	if h := b.Hold(other, 10_000); h != 10_000 {
		t.Fatalf("other key's Hold = %d, want 10000", h)
	}

	// Spending the exact balance leaves zero; a hold is still refused.
	exact := "exact"
	holdSetBalances(b, exact, 5_000, 0)
	b.Charge(exact, 5_000)
	if bal := b.Balance(exact); bal != 0 {
		t.Fatalf("exact balance after charge %d, want 0", bal)
	}
	if h := b.Hold(exact, 1); h != 0 {
		t.Fatalf("Hold at zero balance returned %d", h)
	}

	// When ETH and USDC are both exhausted, the crossing request also leaves
	// both at their floor and Hold returns 0.
	b.SetETHPrice(2000, b.now())
	const both = "both"
	holdSetBalances(b, both, 4_000, 1_000) // $4 + 0.000001 ETH ($2) = $6
	if v := b.Balance(both); v != 6_000 {
		t.Fatalf("value %d, want 6000", v)
	}
	if h := b.Hold(both, 6_000); h != 6_000 {
		t.Fatalf("Hold 6000 = %d", h)
	}
	b.Charge(both, 8_000)
	usdc, eth := holdState(b, both)
	if usdc != -2_000 || eth != 0 {
		t.Fatalf("after crossing charge: USDC %d, ETH %d; want -2000, 0", usdc, eth)
	}
	b.Release(both, 6_000)
	if h := b.Hold(both, 1); h != 0 {
		t.Fatalf("Hold on exhausted key returned %d", h)
	}
}

// CostAt: zero/negative counts are free, cached is clamped to in, a cached
// price above the input price is charged at the input price, cost is monotone
// in in and out, and it never exceeds 1e15 micro-USD.
func TestHoldCostAtInvariants(t *testing.T) {
	b, _ := newTestBilling(t, t.TempDir())

	// 600k uncached in @ $2 + 400k cached @ $0.50 + 250k out @ $4 = 2,400,000 micro-USD.
	if got := b.CostAt(Price{In: 2, Cached: 0.5, Out: 4}, 1_000_000, 400_000, 250_000); got != 2_400_000 {
		t.Fatalf("CostAt = %d, want 2400000", got)
	}
	if got := b.CostAt(Price{In: 0.25, Cached: 0.125, Out: 0.5}, 8_000, 4_000, 2_000); got != 2_500 {
		t.Fatalf("decimal price CostAt = %d, want 2500", got)
	}
	b.PriceIn, b.PriceCached, b.PriceOut = 2, 0.5, 4
	if got := b.Cost(1_000_000, 400_000, 250_000); got != 2_400_000 {
		t.Fatalf("Cost = %d, want 2400000", got)
	}

	// Zero and negative token counts cost zero.
	for _, tc := range []struct{ in, cached, out int64 }{
		{0, 0, 0}, {-1, 0, 0}, {0, -5, 0}, {0, 0, -1}, {-10, -20, -30}, {-1, 5, 0},
	} {
		if got := b.CostAt(Price{In: 2, Cached: 0.5, Out: 4}, tc.in, tc.cached, tc.out); got != 0 {
			t.Fatalf("CostAt(%d, %d, %d) = %d, want 0", tc.in, tc.cached, tc.out, got)
		}
	}

	// cached > in is clamped to in.
	p := Price{In: 3, Cached: 1, Out: 5}
	if got, want := b.CostAt(p, 100, 500, 0), int64(100); got != want {
		t.Fatalf("cached > in: CostAt = %d, want %d", got, want)
	}
	if a, c := b.CostAt(p, 100, 500, 0), b.CostAt(p, 100, 100, 0); a != c {
		t.Fatalf("cached > in not clamped: %d vs %d", a, c)
	}
	// Cached price above input price is charged at input price.
	pHigh := Price{In: 2, Cached: 100, Out: 4}
	if got := b.CostAt(pHigh, 1_000_000, 1_000_000, 0); got != 2_000_000 {
		t.Fatalf("cached above input: CostAt = %d, want 2000000", got)
	}
	if got := b.CostAt(pHigh, 1_000_000, 400_000, 0); got != 2_000_000 {
		t.Fatalf("partial cached above input: CostAt = %d, want 2000000", got)
	}

	// Never above 1e15 micro-USD.
	const capMicros = int64(1_000_000_000_000_000)
	if got := b.CostAt(Price{In: 1e12, Cached: 1e12, Out: 1e12}, 1e18, 0, 1e18); got != capMicros {
		t.Fatalf("cost cap = %d, want %d", got, capMicros)
	}
	if got := b.CostAt(Price{In: 1e9, Cached: 1e9, Out: 1e9}, math.MaxInt64, 0, math.MaxInt64); got != capMicros {
		t.Fatalf("huge cost cap = %d, want %d", got, capMicros)
	}

	rng := holdRNG()
	for i := 0; i < 20_000; i++ {
		pr := Price{In: rng.Float64() * 100, Cached: rng.Float64() * 100, Out: rng.Float64() * 100}
		in := rng.Int64N(10_000_000)
		cached := rng.Int64N(12_000_000) // sometimes greater than in
		out := rng.Int64N(10_000_000)
		got := b.CostAt(pr, in, cached, out)
		if got < 0 || got > capMicros {
			t.Fatalf("CostAt(%+v, %d, %d, %d) = %d out of range", pr, in, cached, out, got)
		}
		din := 1 + rng.Int64N(100_000)
		if more := b.CostAt(pr, in+din, cached, out); more < got {
			t.Fatalf("not monotone in in: %d -> %d (%+v, cached %d, out %d)", got, more, pr, cached, out)
		}
		dout := 1 + rng.Int64N(100_000)
		if more := b.CostAt(pr, in, cached, out+dout); more < got {
			t.Fatalf("not monotone in out: %d -> %d (%+v, in %d, cached %d)", got, more, pr, in, cached)
		}
		dc := rng.Int64N(100_000)
		if more := b.CostAt(pr, in, cached+dc, out); more > got {
			t.Fatalf("more cached tokens cost more: %d -> %d (%+v, in %d, cached %d)", got, more, pr, in, cached)
		}
		if a, c := b.CostAt(pr, in, in+dc+1, out), b.CostAt(pr, in, in, out); a != c {
			t.Fatalf("cached above in not clamped to in: %d vs %d", a, c)
		}
		prHigh := pr
		prHigh.Cached = pr.In + 1 + rng.Float64()*50
		if a, c := b.CostAt(prHigh, in, in, out), b.CostAt(Price{In: pr.In, Cached: pr.In, Out: pr.Out}, in, in, out); a != c {
			t.Fatalf("cached price above input not charged at input: %d vs %d", a, c)
		}
	}
}

// A Charge followed by Flush is durable: reopening the same state file gives
// back identical USDC and ETH balances.
func TestHoldChargeFlushPersists(t *testing.T) {
	b, _ := newTestBilling(t, t.TempDir())
	const price = 2000.0
	b.SetETHPrice(price, b.now())
	holdSetBalances(b, "k1", 2_000_000, 5_000_000)
	holdSetBalances(b, "k2", 777_000, 0)

	// $3 takes $2 of USDC and then 500,000 gwei ($1) of ETH.
	if g, m := b.Charge("k1", 3_000_000); g != 500_000 || m != 1_000_000 {
		t.Fatalf("Charge returned (%d, %d), want (500000, 1000000)", g, m)
	}
	usdc1, eth1 := holdState(b, "k1")
	if usdc1 != 0 || eth1 != 4_500_000 {
		t.Fatalf("k1 state after charge: USDC %d, ETH %d; want 0, 4500000", usdc1, eth1)
	}
	before := b.Balance("k1")
	if before != 9_000_000 {
		t.Fatalf("k1 value before flush %d, want 9000000", before)
	}
	b.Flush()
	b.Flush() // a second flush changes nothing

	b2, err := OpenBilling(b.path, testPayTo, nil, 1, 0.25, 4)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	b2.SetETHPrice(price, b2.now())
	for _, tc := range []struct {
		key        string
		wantUSDC   int64
		wantETH    int64
		wantMicros int64
	}{
		{"k1", 0, 4_500_000, 9_000_000},
		{"k2", 777_000, 0, 777_000},
	} {
		usdc, eth := holdState(b2, tc.key)
		if usdc != tc.wantUSDC || eth != tc.wantETH {
			t.Fatalf("%s persisted as USDC %d, ETH %d; want %d, %d", tc.key, usdc, eth, tc.wantUSDC, tc.wantETH)
		}
		if got := b2.Balance(tc.key); got != tc.wantMicros {
			t.Fatalf("%s value after reopen %d, want %d", tc.key, got, tc.wantMicros)
		}
	}
	if got := b2.Balance("k1"); got != before {
		t.Fatalf("reopened k1 balance %d, want %d", got, before)
	}
	b2.mu.Lock()
	nBal, nETH := len(b2.st.Balances), len(b2.st.ETH)
	b2.mu.Unlock()
	if nBal != 2 || nETH != 2 {
		t.Fatalf("state maps after reopen have %d balances and %d ETH entries, want 2 and 2", nBal, nETH)
	}
}

// Valuing ETH never rounds up: a key's gwei are worth at most their exact
// USD value, so a hold or a charge cannot use a fraction of a micro-USD it
// does not have.
func TestHoldGweiValueNeverRoundsUp(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	for range 100_000 {
		g := r.Int64N(1e12) + 1
		p := 500 + r.Float64()*19500
		exact := float64(g) * p / 1e3
		if got := gweiToMicros(g, p); float64(got) > exact {
			t.Fatalf("gweiToMicros(%d, %v) = %d > exact %v", g, p, got, exact)
		}
	}
}
