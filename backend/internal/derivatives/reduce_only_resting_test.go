package derivatives_test

import (
	"testing"

	"cryptoex/internal/models"
	"cryptoex/internal/num"
	"cryptoex/internal/store"
)

func restReduceOnlyAsk(t *testing.T, positionQty, askQty, closedQty string) (*store.Store, *models.PerpOrder, *models.PerpOrder) {
	t.Helper()
	st, mgr := setup(t)
	eng, _ := mgr.Get("BTC-PERP")
	const m, a = int64(1), int64(2)
	credit(t, st, m, "100000")
	credit(t, st, a, "100000")
	openLong(t, st, eng, m, a, "50000", positionQty, 10)

	place := func(o models.PerpOrder) *models.PerpOrder {
		t.Helper()
		o.Leverage = 10
		out, err := eng.Place(&o)
		if err != nil {
			t.Fatalf("place %+v: %v", o, err)
		}
		return out
	}
	ask := place(models.PerpOrder{UserID: a, Side: models.Sell, Type: models.TypeLimit, ReduceOnly: true,
		Price: num.MustParse("51000"), Quantity: num.MustParse(askQty)})
	// A shrinks the position by other means while the ask is resting.
	place(models.PerpOrder{UserID: m, Side: models.Buy, Type: models.TypeLimit,
		Price: num.MustParse("50000"), Quantity: num.MustParse(closedQty)})
	place(models.PerpOrder{UserID: a, Side: models.Sell, Type: models.TypeMarket, Quantity: num.MustParse(closedQty)})
	// M now lifts the whole resting ask.
	taker := place(models.PerpOrder{UserID: m, Side: models.Buy, Type: models.TypeLimit,
		Price: num.MustParse("51000"), Quantity: num.MustParse(askQty)})
	ask, err := st.GetPerpOrder(ask.ID)
	if err != nil {
		t.Fatal(err)
	}
	return st, ask, taker
}

// A resting reduce-only order whose position is already closed must not open a
// new one when it is hit.
func TestRestingReduceOnlyNeverOpens(t *testing.T) {
	st, ask, taker := restReduceOnlyAsk(t, "0.01", "0.01", "0.01")
	if pos, _ := st.GetPosition(2, "BTC-PERP"); pos.Side != models.Flat {
		t.Errorf("reduce-only order opened a %s of %s", pos.Side, pos.Size)
	}
	if ask.Status != models.StatusCanceled {
		t.Errorf("stale reduce-only order status = %s, want canceled", ask.Status)
	}
	if taker.Filled.Sign() != 0 {
		t.Errorf("taker filled %s against a dead order", taker.Filled)
	}
}

// If the position shrank below the order size, the order fills only what is
// left of it instead of flipping to the other side.
func TestRestingReduceOnlyNeverFlips(t *testing.T) {
	st, ask, taker := restReduceOnlyAsk(t, "0.01", "0.01", "0.006")
	if pos, _ := st.GetPosition(2, "BTC-PERP"); pos.Side != models.Flat {
		t.Errorf("reduce-only order flipped the position to a %s of %s", pos.Side, pos.Size)
	}
	if ask.Filled.String() != "0.004" || ask.Status != models.StatusCanceled {
		t.Errorf("ask filled %s status %s, want 0.004 canceled", ask.Filled, ask.Status)
	}
	if taker.Filled.String() != "0.004" {
		t.Errorf("taker filled %s, want 0.004", taker.Filled)
	}
}
