package derivatives_test

import (
	"testing"

	"cryptoex/internal/derivatives"
	"cryptoex/internal/models"
	"cryptoex/internal/num"
)

func placeLimit(t *testing.T, eng *derivatives.Engine, uid int64, side models.Side, price, qty string, lev int) *models.PerpOrder {
	t.Helper()
	o, err := eng.Place(&models.PerpOrder{UserID: uid, Side: side, Type: models.TypeLimit,
		Price: num.MustParse(price), Quantity: num.MustParse(qty), Leverage: lev})
	if err != nil {
		t.Fatalf("limit %s %s@%s for user %d: %v", side, qty, price, uid, err)
	}
	return o
}

// A resting order that closes a position does not need its order margin. Once
// it has filled, nothing may stay locked: the order is gone, so no later cancel
// could ever release it.
func TestRestingCloseReleasesOrderMargin(t *testing.T) {
	st, mgr := setup(t)
	eng, _ := mgr.Get("BTC-PERP")
	const m, a = int64(1), int64(2)
	credit(t, st, m, "100000")
	credit(t, st, a, "100000")
	openLong(t, st, eng, m, a, "50000", "0.01", 10)

	// A rests a plain (not reduce-only) ask; M lifts it in two fills.
	placeLimit(t, eng, a, models.Sell, "51000", "0.01", 10)
	placeLimit(t, eng, m, models.Buy, "51000", "0.004", 10)

	// Remaining: position margin 50*0.6 = 30, order margin 51000*0.006/10 = 30.6.
	if _, locked := bal(t, st, a); locked != "60.6" {
		t.Errorf("locked after partial close = %s, want 60.6", locked)
	}
	placeLimit(t, eng, m, models.Buy, "51000", "0.006", 10)

	pos, _ := st.GetPosition(a, "BTC-PERP")
	if pos.Side != models.Flat {
		t.Fatalf("position = %+v, want flat", pos)
	}
	if _, locked := bal(t, st, a); locked != "0" {
		t.Errorf("flat with no open orders but %s USDT still locked", locked)
	}
}

// An order reserves margin at its own leverage but the position it adds to
// keeps its original leverage, so the surplus must be handed back on fill.
func TestRestingIncreaseReleasesSurplusMargin(t *testing.T) {
	st, mgr := setup(t)
	eng, _ := mgr.Get("BTC-PERP")
	const m, a = int64(1), int64(2)
	credit(t, st, m, "100000")
	credit(t, st, a, "100000")
	openLong(t, st, eng, m, a, "50000", "0.01", 10)

	placeLimit(t, eng, a, models.Buy, "50000", "0.01", 1) // locks the full 500
	placeLimit(t, eng, m, models.Sell, "50000", "0.01", 10)

	pos, _ := st.GetPosition(a, "BTC-PERP")
	if _, locked := bal(t, st, a); locked != pos.Margin.String() {
		t.Errorf("locked = %s, want exactly the position margin %s", locked, pos.Margin)
	}
}

// Closing a position frees margin, and the fee can be paid from it. A trader
// with no free balance must still be able to get out.
func TestCloseWithNoAvailableBalance(t *testing.T) {
	st, mgr := setup(t)
	eng, _ := mgr.Get("BTC-PERP")
	const m, a = int64(1), int64(2)
	credit(t, st, m, "100000")
	credit(t, st, a, "50.3") // margin 50 + taker fee 0.3
	openLong(t, st, eng, m, a, "50000", "0.01", 10)
	if av, _ := bal(t, st, a); av != "0" {
		t.Fatalf("setup: available = %s, want 0", av)
	}

	placeLimit(t, eng, m, models.Buy, "50000", "0.01", 10)
	if _, err := eng.Place(&models.PerpOrder{UserID: a, Side: models.Sell, Type: models.TypeMarket,
		Quantity: num.MustParse("0.01"), Leverage: 10, ReduceOnly: true}); err != nil {
		t.Fatalf("close rejected: %v", err)
	}
	if av, locked := bal(t, st, a); av != "49.7" || locked != "0" {
		t.Errorf("balance = %s/%s, want 49.7/0", av, locked)
	}
}
