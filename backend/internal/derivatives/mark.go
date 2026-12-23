package derivatives

import (
	"slices"

	"cryptoex/internal/num"
)

// The mark price decides who gets liquidated, so no single trade may move it.
// Every sample takes the median of best bid, best ask and last trade on both the
// spot and the perp market, and the mark is
//
//	median(spot over the window) + median(perp - spot over the window)
//
// with the second term capped. A spike has to be held for half the window before
// it counts, and moving only the perp market can never shift the mark further
// than basisCap from spot.
const (
	markWindow     = 15 // samples kept: 30s at one sample per liquidation tick
	markMinSamples = markWindow/2 + 1
)

// basisCap bounds how far the mark may sit from the index (0.25%).
var basisCap = num.MustParse("0.0025")

type markTracker struct {
	index, perp, basis []num.Dec
}

func push(window []num.Dec, v num.Dec) []num.Dec {
	if len(window) == markWindow {
		copy(window, window[1:])
		window = window[:markWindow-1]
	}
	return append(window, v)
}

// sample records one observation; a zero price means the market has none yet.
func (t *markTracker) sample(index, perp num.Dec) {
	if perp.Sign() > 0 {
		t.perp = push(t.perp, perp)
	}
	if index.Sign() <= 0 {
		return
	}
	t.index = push(t.index, index)
	if perp.Sign() > 0 {
		t.basis = push(t.basis, perp.Sub(index))
	}
}

func (t *markTracker) indexPrice() num.Dec { return median(t.index) }

// mark returns the fair price, or zero without samples. A market whose spot pair
// has never traded falls back to its own smoothed price.
func (t *markTracker) mark() num.Dec {
	index := t.indexPrice()
	if index.IsZero() {
		return median(t.perp)
	}
	limit := index.Mul(basisCap)
	return index.Add(num.Max(limit.Neg(), num.Min(limit, median(t.basis))))
}

// ready reports whether there is enough history to liquidate on. Right after
// startup one odd print would otherwise be the whole window.
func (t *markTracker) ready() bool {
	return len(t.index) >= markMinSamples || (len(t.index) == 0 && len(t.perp) >= markMinSamples)
}

// median returns the middle value (the lower of the two for an even count), or
// zero for an empty slice.
func median(v []num.Dec) num.Dec {
	if len(v) == 0 {
		return num.Zero
	}
	s := slices.Clone(v)
	slices.SortFunc(s, num.Dec.Cmp)
	return s[(len(s)-1)/2]
}
