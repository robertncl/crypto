package store_test

import (
	"math/rand"
	"path/filepath"
	"strings"
	"testing"

	"cryptoex/internal/db"
	"cryptoex/internal/models"
	"cryptoex/internal/num"
	"cryptoex/internal/store"
)

func seedTrades(tb testing.TB, n int) *store.Store {
	tb.Helper()
	conn, err := db.Open(filepath.Join(tb.TempDir(), "trades.db"))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { conn.Close() })
	tx, err := conn.Begin()
	if err != nil {
		tb.Fatal(err)
	}
	rng := rand.New(rand.NewSource(1))
	markets := []string{"BTC-USDT", "ETH-USDT", "BTC-PERP"}
	ts := int64(1_700_000_000)
	for i := 0; i < n; i++ {
		ts += rng.Int63n(20)
		buyer := rng.Int63n(4) + 1
		if _, err := tx.Exec(`INSERT INTO trades(market,price,quantity,quote_qty,taker_side,buy_order_id,sell_order_id,buy_user_id,sell_user_id,created_at)
			VALUES(?,?,?,?,'buy','b','s',?,?,?)`, markets[rng.Intn(3)], 1000+rng.Int63n(500), 1+rng.Int63n(9), 1, buyer, rng.Int63n(4)+1, ts); err != nil {
			tb.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	return store.New(conn)
}

// referenceCandles folds the whole history forwards: slow, but obviously right.
func referenceCandles(tb testing.TB, st *store.Store, market string, sec int64, limit int) []models.Candle {
	tb.Helper()
	rows, err := st.DB().Query(`SELECT price,quantity,created_at FROM trades WHERE market=? ORDER BY id`, market)
	if err != nil {
		tb.Fatal(err)
	}
	defer rows.Close()
	var out []models.Candle
	for rows.Next() {
		var p, q, ts int64
		if err := rows.Scan(&p, &q, &ts); err != nil {
			tb.Fatal(err)
		}
		price, bt := num.FromRaw(p), ts/sec*sec
		if len(out) == 0 || out[len(out)-1].Time != bt {
			out = append(out, models.Candle{Time: bt, Open: price, High: price, Low: price})
		}
		c := &out[len(out)-1]
		c.High, c.Low, c.Close = num.Max(c.High, price), num.Min(c.Low, price), price
		c.Volume = c.Volume.Add(num.FromRaw(q))
	}
	return out[max(0, len(out)-limit):]
}

func TestCandlesMatchFullScan(t *testing.T) {
	st := seedTrades(t, 3000)
	for _, sec := range []int64{60, 900, 1800, 3600, 14400, 86400} {
		for _, limit := range []int{1, 7, 100000} {
			got, err := st.Candles("BTC-USDT", sec, limit)
			if err != nil {
				t.Fatal(err)
			}
			want := referenceCandles(t, st, "BTC-USDT", sec, limit)
			if len(got) != len(want) {
				t.Fatalf("%ds/%d: %d candles, want %d", sec, limit, len(got), len(want))
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("%ds/%d: candle %d = %+v, want %+v", sec, limit, i, got[i], want[i])
				}
			}
		}
	}
}

func TestListTradesByUserMergesBothSides(t *testing.T) {
	st := seedTrades(t, 2000)
	for _, market := range []string{"", "BTC-USDT"} {
		got, err := st.ListTradesByUser(1, market, 50)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := st.DB().Query(`SELECT id FROM trades WHERE (buy_user_id=1 OR sell_user_id=1) AND (?='' OR market=?) ORDER BY id DESC LIMIT 50`, market, market)
		if err != nil {
			t.Fatal(err)
		}
		var want []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			want = append(want, id)
		}
		rows.Close()
		if len(got) != len(want) {
			t.Fatalf("market %q: %d trades, want %d", market, len(got), len(want))
		}
		for i := range want {
			if got[i].ID != want[i] {
				t.Fatalf("market %q: trade %d has id %d, want %d", market, i, got[i].ID, want[i])
			}
		}
	}
}

// Newest-first lists must walk an index, not sort a market's whole history.
func TestTradeListsDoNotSort(t *testing.T) {
	st := seedTrades(t, 10)
	for _, q := range []string{
		`SELECT price FROM trades WHERE market='BTC-USDT' ORDER BY id DESC LIMIT 50`,
		`SELECT price FROM trades WHERE buy_user_id=1 ORDER BY id DESC LIMIT 50`,
		`SELECT price FROM trades WHERE sell_user_id=1 ORDER BY id DESC LIMIT 50`,
	} {
		rows, err := st.DB().Query(`EXPLAIN QUERY PLAN ` + q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var a, b, c int
			var detail string
			if err := rows.Scan(&a, &b, &c, &detail); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(detail, "TEMP B-TREE") {
				t.Errorf("%s\n  plan: %s", q, detail)
			}
		}
		rows.Close()
	}
}

func BenchmarkTradeQueries(b *testing.B) {
	st := seedTrades(b, 200_000)
	b.Run("Candles1m", func(b *testing.B) {
		for b.Loop() {
			_, _ = st.Candles("BTC-USDT", 60, 300)
		}
	})
	b.Run("Candles1d", func(b *testing.B) {
		for b.Loop() {
			_, _ = st.Candles("BTC-USDT", 86400, 300)
		}
	})
	b.Run("MarketTrades", func(b *testing.B) {
		for b.Loop() {
			_, _ = st.ListTradesByMarket("BTC-USDT", 50)
		}
	})
	b.Run("UserTrades", func(b *testing.B) {
		for b.Loop() {
			_, _ = st.ListTradesByUser(1, "", 100)
		}
	})
}
