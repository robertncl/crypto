package wallet

import (
	"path/filepath"
	"testing"

	"cryptoex/internal/db"
	"cryptoex/internal/num"
	"cryptoex/internal/store"
	"cryptoex/internal/ws"
)

// If the withdrawal cannot be recorded, the balance must not be debited.
func TestFailedWithdrawalDebitsNothing(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	st := store.New(conn)
	u, err := st.CreateUser("w@test.com", "x", "user", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetKYCStatus(u.ID, "verified"); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyPostings("seed", 1, []store.Posting{{UserID: u.ID, Asset: "USDT", DeltaAvailable: num.MustParse("100"), Reason: "seed"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`CREATE TRIGGER no_txns BEFORE INSERT ON wallet_txns BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := NewService(st, ws.NewHub()).Withdraw(u.ID, "USDT", "Taddress", num.MustParse("50")); err == nil {
		t.Fatal("expected the insert to fail")
	}
	if b, _ := st.GetBalance(u.ID, "USDT"); b.Available.String() != "100" {
		t.Errorf("available = %s, want 100", b.Available)
	}
}
