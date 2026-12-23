package wallet

import (
	"errors"
	"testing"
	"time"

	"cryptoex/internal/models"
	"cryptoex/internal/num"
	"cryptoex/internal/store"
)

// A restart loses the confirmation goroutines. Resume must finish the work
// without crediting anything twice.
func TestResumeFinishesInterruptedTransactions(t *testing.T) {
	s, st := newService(t)
	insert := func(id string, uid int64, typ models.TxnType, status models.TxnStatus, conf int, txid string) {
		t.Helper()
		if err := st.InsertTxn(&models.WalletTxn{ID: id, UserID: uid, Asset: "USDT", Type: typ,
			Amount: num.MustParse("50"), Status: status, Confirmations: conf, TxID: txid, CreatedAt: 1, UpdatedAt: 1}); err != nil {
			t.Fatal(err)
		}
	}
	insert("new", 1, models.TxnDeposit, models.TxnPending, 0, "0xa")
	insert("done", 2, models.TxnDeposit, models.TxnCompleted, 1, "0xb")
	insert("out", 3, models.TxnWithdrawal, models.TxnConfirmed, 0, "0xkeep")
	// Credited by an older version that stopped before saving the status.
	insert("paid", 4, models.TxnDeposit, models.TxnPending, 0, "0xc")
	if err := st.ApplyPostings("deposit:paid", 1, []store.Posting{{UserID: 4, Asset: "USDT",
		DeltaAvailable: num.MustParse("50"), Reason: "deposit", Ref: "paid"}}); err != nil {
		t.Fatal(err)
	}

	if n, err := s.Resume(); err != nil || n != 3 {
		t.Fatalf("Resume = %d, %v; want 3 transactions", n, err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		left, err := st.ListUnfinishedTxns()
		if err != nil {
			t.Fatal(err)
		}
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still unfinished: %+v", left)
		}
	}
	for uid, want := range map[int64]string{1: "50", 2: "0", 3: "0", 4: "50"} {
		if b, _ := st.GetBalance(uid, "USDT"); b.Available.String() != want {
			t.Errorf("user %d balance = %s, want %s", uid, b.Available, want)
		}
	}
	if out, _ := st.ListTxns(3, 1); out[0].Status != models.TxnCompleted || out[0].TxID != "0xkeep" {
		t.Errorf("withdrawal = %+v, want completed with its original txid", out[0])
	}
	if n, err := s.Resume(); err != nil || n != 0 {
		t.Errorf("second Resume = %d, %v; want nothing left", n, err)
	}
}

func TestCompleteDepositPaysOnce(t *testing.T) {
	_, st := newService(t)
	txn := &models.WalletTxn{ID: "d", UserID: 1, Asset: "USDT", Type: models.TxnDeposit,
		Amount: num.MustParse("50"), Status: models.TxnPending}
	if err := st.InsertTxn(txn); err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteDeposit(txn, 1); err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteDeposit(txn, 2); !errors.Is(err, store.ErrNotActive) {
		t.Errorf("second completion: %v, want ErrNotActive", err)
	}
	if b, _ := st.GetBalance(1, "USDT"); b.Available.String() != "50" {
		t.Errorf("balance = %s, want 50", b.Available)
	}
}
