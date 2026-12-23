package derivatives

import (
	"path/filepath"
	"testing"

	"cryptoex/internal/db"
	"cryptoex/internal/market"
	"cryptoex/internal/models"
	"cryptoex/internal/num"
	"cryptoex/internal/store"
	"cryptoex/internal/ws"
)

func d(s string) num.Dec { return num.MustParse(s) }

func filled(index, perp string) *markTracker {
	t := &markTracker{}
	for i := 0; i < markWindow; i++ {
		t.sample(d(index), d(perp))
	}
	return t
}

func TestMarkFollowsIndexPlusBasis(t *testing.T) {
	if got := filled("50000", "50050").mark(); got != d("50050") {
		t.Errorf("mark = %s, want 50050", got)
	}
	// However far the perp goes, the mark stays within 0.25% of the index.
	for perp, want := range map[string]string{"80000": "50125", "1": "49875"} {
		if got := filled("50000", perp).mark(); got != d(want) {
			t.Errorf("perp %s: mark = %s, want %s", perp, got, want)
		}
	}
}

func TestMarkIgnoresShortSpikes(t *testing.T) {
	m := filled("50000", "50000")
	for i := 0; i < markWindow/2; i++ { // just under half the window
		m.sample(d("30000"), d("20000"))
		if got := m.mark(); got != d("50000") {
			t.Fatalf("after %d spiked samples mark = %s, want 50000", i+1, got)
		}
	}
	// A real move does get through.
	for i := 0; i < markWindow; i++ {
		m.sample(d("45000"), d("45000"))
	}
	if got := m.mark(); got != d("45000") {
		t.Errorf("after a sustained move mark = %s, want 45000", got)
	}
}

func TestMarkWithoutIndex(t *testing.T) {
	m := &markTracker{}
	if m.mark() != num.Zero || m.ready() {
		t.Error("an empty tracker has a mark")
	}
	for i := 0; i < markMinSamples; i++ {
		if m.ready() {
			t.Fatalf("ready after %d samples", i)
		}
		m.sample(num.Zero, d("100"))
	}
	if m.mark() != d("100") || !m.ready() {
		t.Errorf("mark = %s ready = %v, want the perp's own price", m.mark(), m.ready())
	}
}

// One extreme perp trade used to become the mark and liquidate other traders.
func TestPerpSweepDoesNotLiquidate(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	st := store.New(conn)
	hub := ws.NewHub()
	md := market.NewService(st, hub)
	spot, _ := st.ListMarkets()
	md.Init(spot)
	mgr := NewManager(st, md, hub, 60)
	perps, _ := st.ListPerpMarkets()
	if err := mgr.Init(perps); err != nil {
		t.Fatal(err)
	}
	eng, _ := mgr.Get("BTC-PERP")
	const maker, victim, attacker = int64(1), int64(2), int64(3)
	for _, uid := range []int64{maker, victim, attacker} {
		if err := st.ApplyPostings("seed", 0, []store.Posting{{UserID: uid, Asset: "USDT", DeltaAvailable: d("100000"), Reason: "seed"}}); err != nil {
			t.Fatal(err)
		}
	}
	trade := func(seller, buyer int64, price string) {
		t.Helper()
		for _, o := range []models.PerpOrder{{UserID: buyer, Side: models.Buy}, {UserID: seller, Side: models.Sell}} {
			o.Type, o.Price, o.Quantity, o.Leverage = models.TypeLimit, d(price), d("0.01"), 50
			if _, err := eng.Place(&o); err != nil {
				t.Fatal(err)
			}
		}
	}
	tick := func(n int) {
		for i := 0; i < n; i++ {
			if mgr.sampleMark(eng) {
				eng.CheckLiquidations(mgr.MarkPrice("BTC-PERP"))
			}
		}
	}
	size := func() string {
		p, err := st.GetPosition(victim, "BTC-PERP")
		if err != nil {
			t.Fatal(err)
		}
		return p.Size.String()
	}

	md.OnTrade(models.Trade{Market: "BTC-USDT", Price: d("50000"), Quantity: d("1")})
	trade(maker, victim, "50000")
	tick(markWindow)

	trade(attacker, maker, "30000") // a print 40% below the market
	tick(markWindow)                // even if it is held for the whole window
	if size() != "0.01" {
		t.Fatal("a perp-only price move liquidated the position")
	}

	md.OnTrade(models.Trade{Market: "BTC-USDT", Price: d("45000"), Quantity: d("1")})
	tick(markWindow)
	if size() != "0" {
		t.Error("a sustained fall in the index did not liquidate the position")
	}
}
