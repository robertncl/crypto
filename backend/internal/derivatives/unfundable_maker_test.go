package derivatives_test

import (
	"testing"

	"cryptoex/internal/models"
	"cryptoex/internal/num"
)

// A resting order locks its margin but not its fee. If its owner has no free
// balance left when it is hit, that order must be dropped. It must not fail the
// incoming order, or one unfunded order at the top of the book would stop
// everyone else from trading.
func TestUnfundableMakerDoesNotBlockBook(t *testing.T) {
	st, mgr := setup(t)
	eng, _ := mgr.Get("BTC-PERP")
	const attacker, maker, taker = int64(1), int64(2), int64(3)
	credit(t, st, attacker, "50") // exactly the margin, nothing for the fee
	credit(t, st, maker, "100000")
	credit(t, st, taker, "100000")

	ask := func(uid int64, price string) *models.PerpOrder {
		t.Helper()
		o, err := eng.Place(&models.PerpOrder{UserID: uid, Side: models.Sell, Type: models.TypeLimit,
			Price: num.MustParse(price), Quantity: num.MustParse("0.01"), Leverage: 10})
		if err != nil {
			t.Fatalf("ask: %v", err)
		}
		return o
	}
	poison := ask(attacker, "50000")
	ask(maker, "50010")

	got, err := eng.Place(&models.PerpOrder{UserID: taker, Side: models.Buy, Type: models.TypeMarket,
		Quantity: num.MustParse("0.01"), Leverage: 10})
	if err != nil {
		t.Fatalf("taker rejected because of someone else's balance: %v", err)
	}
	if got.Filled.String() != "0.01" || got.AvgPrice.String() != "50010" {
		t.Errorf("filled %s @ %s, want 0.01 @ 50010", got.Filled, got.AvgPrice)
	}
	if o, _ := st.GetPerpOrder(poison.ID); o.Status != models.StatusCanceled {
		t.Errorf("unfundable order status = %s, want canceled", o.Status)
	}
	if av, locked := bal(t, st, attacker); av != "50" || locked != "0" {
		t.Errorf("attacker balance = %s/%s, want the margin back (50/0)", av, locked)
	}
}

// The taker's own shortfall is still the taker's error, and it must not cost
// the maker their order.
func TestUnfundableTakerStillRejected(t *testing.T) {
	st, mgr := setup(t)
	eng, _ := mgr.Get("BTC-PERP")
	credit(t, st, 1, "100000")
	credit(t, st, 2, "50")
	maker, err := eng.Place(&models.PerpOrder{UserID: 1, Side: models.Sell, Type: models.TypeLimit,
		Price: num.MustParse("50000"), Quantity: num.MustParse("0.01"), Leverage: 10})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Place(&models.PerpOrder{UserID: 2, Side: models.Buy, Type: models.TypeMarket,
		Quantity: num.MustParse("0.01"), Leverage: 10}); err == nil {
		t.Fatal("unfunded taker was accepted")
	}
	if o, _ := st.GetPerpOrder(maker.ID); o.Status != models.StatusOpen {
		t.Errorf("maker status = %s, want open", o.Status)
	}
}
