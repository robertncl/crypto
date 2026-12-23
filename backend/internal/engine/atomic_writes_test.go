package engine_test

import (
	"testing"

	"cryptoex/internal/engine"
	"cryptoex/internal/market"
	"cryptoex/internal/models"
	"cryptoex/internal/num"
	"cryptoex/internal/store"
	"cryptoex/internal/ws"
)

func failWrites(t *testing.T, st *store.Store, name, when string) (restore func()) {
	t.Helper()
	if _, err := st.DB().Exec(`CREATE TRIGGER ` + name + ` BEFORE ` + when + ` BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := st.DB().Exec(`DROP TRIGGER ` + name); err != nil {
			t.Fatal(err)
		}
	}
}

func wantBalance(t *testing.T, st *store.Store, uid int64, asset, avail, locked string) {
	t.Helper()
	b, err := st.GetBalance(uid, asset)
	if err != nil {
		t.Fatal(err)
	}
	if b.Available.String() != avail || b.Locked.String() != locked {
		t.Errorf("user %d %s = %s/%s, want %s/%s", uid, asset, b.Available, b.Locked, avail, locked)
	}
}

// If the order row cannot be written, its funds must not stay locked.
func TestFailedInsertLocksNothing(t *testing.T) {
	st, mgr := setup(t)
	eng, _ := mgr.Get("BTC-USDT")
	credit(t, st, 1, "USDT", "1000")
	failWrites(t, st, "no_orders", "INSERT ON orders")
	if _, err := eng.Place(&models.Order{UserID: 1, Side: models.Buy, Type: models.TypeLimit,
		Price: num.MustParse("50000"), Quantity: num.MustParse("0.01")}); err == nil {
		t.Fatal("expected the insert to fail")
	}
	wantBalance(t, st, 1, "USDT", "1000", "0")
}

// A cancel is all or nothing: if the status cannot be saved, the funds stay
// locked with the still-open order instead of being released from under it.
func TestFailedCancelKeepsFundsWithOrder(t *testing.T) {
	st, mgr := setup(t)
	eng, _ := mgr.Get("BTC-USDT")
	credit(t, st, 1, "USDT", "1000")
	o, err := eng.Place(&models.Order{UserID: 1, Side: models.Buy, Type: models.TypeLimit,
		Price: num.MustParse("50000"), Quantity: num.MustParse("0.01")})
	if err != nil {
		t.Fatal(err)
	}
	restore := failWrites(t, st, "no_updates", "UPDATE ON orders")
	if err := eng.Cancel(o.ID, 1); err == nil {
		t.Error("cancel reported success although it was not saved")
	}
	restore()
	wantBalance(t, st, 1, "USDT", "500", "500")

	// After a restart the order is back and can be canceled normally.
	eng = restart(t, st)
	if err := eng.Cancel(o.ID, 1); err != nil {
		t.Fatal(err)
	}
	wantBalance(t, st, 1, "USDT", "1000", "0")
}

func restart(t *testing.T, st *store.Store) *engine.Engine {
	t.Helper()
	markets, err := st.ListMarkets()
	if err != nil {
		t.Fatal(err)
	}
	hub := ws.NewHub()
	md := market.NewService(st, hub)
	md.Init(markets)
	mgr := engine.NewManager(st, md, hub)
	if err := mgr.Init(markets); err != nil {
		t.Fatal(err)
	}
	eng, _ := mgr.Get("BTC-USDT")
	return eng
}

// A market order left open by a crash has price 0. Rebuilding it into the book
// would offer the user's BTC for nothing.
func TestInterruptedMarketOrderIsClosedOnRestart(t *testing.T) {
	st, _ := setup(t)
	credit(t, st, 1, "BTC", "1")
	credit(t, st, 2, "USDT", "1000")
	open := func(o *models.Order, asset, locked string) {
		t.Helper()
		o.Market, o.Type, o.Status = "BTC-USDT", models.TypeMarket, models.StatusOpen
		amt := num.MustParse(locked)
		if err := st.ApplyPostings("lock:"+o.ID, 1, []store.Posting{{UserID: o.UserID, Asset: asset,
			DeltaAvailable: amt.Neg(), DeltaLocked: amt, Reason: "order_lock", Ref: o.ID}}); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertOrder(o); err != nil {
			t.Fatal(err)
		}
	}
	open(&models.Order{ID: "sell", UserID: 1, Side: models.Sell, Quantity: num.MustParse("0.5")}, "BTC", "0.5")
	open(&models.Order{ID: "buy", UserID: 2, Side: models.Buy, Quantity: num.MustParse("400")}, "USDT", "400")

	eng := restart(t, st)
	if d := eng.Depth(5); len(d.Asks) != 0 || len(d.Bids) != 0 {
		t.Errorf("interrupted market orders are in the book: %+v", d)
	}
	wantBalance(t, st, 1, "BTC", "1", "0")
	wantBalance(t, st, 2, "USDT", "1000", "0")
	for _, id := range []string{"sell", "buy"} {
		if o, _ := st.GetOrder(id); o.Status != models.StatusCanceled {
			t.Errorf("%s order status = %s, want canceled", id, o.Status)
		}
	}
}

func BenchmarkPlaceCancel(b *testing.B) {
	st, mgr := setup(b)
	eng, _ := mgr.Get("BTC-USDT")
	if err := st.ApplyPostings("seed", 0, []store.Posting{{UserID: 1, Asset: "USDT", DeltaAvailable: num.MustParse("1000000"), Reason: "seed"}}); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		o, err := eng.Place(&models.Order{UserID: 1, Side: models.Buy, Type: models.TypeLimit,
			Price: num.MustParse("50000"), Quantity: num.MustParse("0.01")})
		if err != nil {
			b.Fatal(err)
		}
		if err := eng.Cancel(o.ID, 1); err != nil {
			b.Fatal(err)
		}
	}
}
