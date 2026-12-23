package derivatives_test

import (
	"testing"

	"cryptoex/internal/derivatives"
	"cryptoex/internal/market"
	"cryptoex/internal/models"
	"cryptoex/internal/num"
	"cryptoex/internal/ws"
)

// If the order row cannot be written, its margin must not stay locked.
func TestPerpFailedInsertLocksNothing(t *testing.T) {
	st, mgr := setup(t)
	eng, _ := mgr.Get("BTC-PERP")
	credit(t, st, 1, "1000")
	if _, err := st.DB().Exec(`CREATE TRIGGER no_orders BEFORE INSERT ON perp_orders BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Place(&models.PerpOrder{UserID: 1, Side: models.Buy, Type: models.TypeLimit,
		Price: num.MustParse("50000"), Quantity: num.MustParse("0.01"), Leverage: 10}); err == nil {
		t.Fatal("expected the insert to fail")
	}
	if av, lk := bal(t, st, 1); av != "1000" || lk != "0" {
		t.Errorf("balance = %s/%s, want 1000/0", av, lk)
	}
}

// A market order left open by a crash has price 0 and must not enter the book.
func TestPerpInterruptedMarketOrderIsClosedOnRestart(t *testing.T) {
	st, _ := setup(t)
	if err := st.InsertPerpOrder(&models.PerpOrder{ID: "mkt", UserID: 1, Market: "BTC-PERP", Side: models.Sell,
		Type: models.TypeMarket, Quantity: num.MustParse("0.01"), Leverage: 10, Status: models.StatusOpen}); err != nil {
		t.Fatal(err)
	}
	perps, err := st.ListPerpMarkets()
	if err != nil {
		t.Fatal(err)
	}
	hub := ws.NewHub()
	mgr := derivatives.NewManager(st, market.NewService(st, hub), hub, 60)
	if err := mgr.Init(perps); err != nil {
		t.Fatal(err)
	}
	eng, _ := mgr.Get("BTC-PERP")
	if d := eng.Depth(5); len(d.Asks) != 0 {
		t.Errorf("interrupted market order is in the book: %+v", d.Asks)
	}
	if o, _ := st.GetPerpOrder("mkt"); o.Status != models.StatusCanceled {
		t.Errorf("status = %s, want canceled", o.Status)
	}
}
