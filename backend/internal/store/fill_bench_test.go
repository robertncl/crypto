package store_test

import (
	"testing"

	"cryptoex/internal/models"
	"cryptoex/internal/num"
)

// BenchmarkInsertTrade includes the trigger that maintains the candle bars.
func BenchmarkInsertTrade(b *testing.B) {
	st := seedTrades(b, 1000)
	one := num.MustParse("1")
	for b.Loop() {
		if _, err := st.InsertTrade(&models.Trade{Market: "BTC-USDT", Price: one, Quantity: one, QuoteQty: one, CreatedAt: 1_800_000_000}); err != nil {
			b.Fatal(err)
		}
	}
}
