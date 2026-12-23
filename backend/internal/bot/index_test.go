package bot

import (
	"math"
	"math/rand"
	"testing"
)

func TestPerpMidStaysNearIndex(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	mid, index := 97000.0, 95000.0 // start 2% apart
	for i := 0; i < 5000; i++ {
		index *= 1 + rng.NormFloat64()*0.0009
		mid = towardIndex(mid*(1+rng.NormFloat64()*0.0011), index)
		if gap := math.Abs(mid/index - 1); i > 20 && gap > 0.012 {
			t.Fatalf("step %d: perp is %.2f%% away from the index", i, gap*100)
		}
	}
	if got := towardIndex(100, 0); got != 100 {
		t.Errorf("without an index the mid should not move, got %v", got)
	}
}
