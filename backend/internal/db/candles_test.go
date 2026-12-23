package db_test

import (
	"math"
	"path/filepath"
	"testing"

	"cryptoex/internal/db"
)

// Opening a database from before the candles table must build it from the
// existing trades exactly as the trigger would have.
func TestCandlesBackfillMatchesTrigger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	conn, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	dump := func() (out [][8]any) {
		t.Helper()
		rows, err := conn.Query(`SELECT * FROM candles ORDER BY market,interval,time`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var r [8]any
			if err := rows.Scan(&r[0], &r[1], &r[2], &r[3], &r[4], &r[5], &r[6], &r[7]); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		return out
	}
	for i := int64(0); i < 500; i++ {
		exec(`INSERT INTO trades(market,price,quantity,quote_qty,taker_side,buy_order_id,sell_order_id,buy_user_id,sell_user_id,created_at)
			VALUES(?,?,?,1,'buy','b','s',1,2,?)`, []string{"A", "B"}[i%2], 100+(i*37)%50, i+1, i*41)
	}
	// Two huge trades: the volume must saturate, not become a float.
	for i := 0; i < 2; i++ {
		exec(`INSERT INTO trades(market,price,quantity,quote_qty,taker_side,buy_order_id,sell_order_id,buy_user_id,sell_user_id,created_at)
			VALUES('HUGE',1,?,1,'buy','b','s',1,2,0)`, int64(math.MaxInt64-1))
	}
	want := dump()
	if last := want[len(want)-1]; last[0] != "HUGE" || last[7] != int64(math.MaxInt64) {
		t.Errorf("huge bar = %v, want a saturated integer volume", last)
	}

	exec(`DROP TRIGGER trades_to_candles`)
	exec(`DROP TABLE candles`)
	conn.Close()
	for i := 0; i < 2; i++ { // the second open must not add anything
		if conn, err = db.Open(path); err != nil {
			t.Fatal(err)
		}
		got := dump()
		if len(got) != len(want) {
			t.Fatalf("open %d: %d bars, want %d", i+1, len(got), len(want))
		}
		for j := range want {
			if got[j] != want[j] {
				t.Fatalf("open %d: bar %d = %v, want %v", i+1, j, got[j], want[j])
			}
		}
		conn.Close()
	}
}
