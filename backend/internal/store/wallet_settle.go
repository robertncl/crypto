package store

import (
	"cryptoex/internal/models"
	"cryptoex/internal/num"
)

// ListUnfinishedTxns returns every deposit and withdrawal still in progress,
// oldest first, so the wallet can pick them up again after a restart.
func (s *Store) ListUnfinishedTxns() ([]models.WalletTxn, error) {
	rows, err := s.db.Query(
		`SELECT id,user_id,asset,type,amount,fee,address,txid,status,confirmations,created_at,updated_at
		 FROM wallet_txns WHERE status IN ('pending','confirmed') ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.WalletTxn
	for rows.Next() {
		var t models.WalletTxn
		var amt, fee int64
		if err := rows.Scan(&t.ID, &t.UserID, &t.Asset, &t.Type, &amt, &fee, &t.Address, &t.TxID,
			&t.Status, &t.Confirmations, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		t.Amount, t.Fee = num.FromRaw(amt), num.FromRaw(fee)
		out = append(out, t)
	}
	return out, rows.Err()
}

// CompleteDeposit credits a deposit and marks it completed in one transaction,
// so it can be retried after a crash without ever paying twice. Two guards make
// that hold: a deposit that is no longer in progress returns ErrNotActive, and
// one already credited in the ledger (older versions credited first and saved
// the status separately) is only marked completed.
func (s *Store) CompleteDeposit(t *models.WalletTxn, now int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	res, err := tx.Exec(
		`UPDATE wallet_txns SET status='completed', confirmations=?, updated_at=?
		 WHERE id=? AND type='deposit' AND status IN ('pending','confirmed')`,
		t.Confirmations, now, t.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrNotActive
	}

	ledgerTxn := "deposit:" + t.ID
	var credited bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM ledger_entries WHERE txn_id=?)`, ledgerTxn).Scan(&credited); err != nil {
		return err
	}
	if !credited {
		if err := applyPostingsTx(tx, ledgerTxn, now, []Posting{{
			UserID: t.UserID, Asset: t.Asset, DeltaAvailable: t.Amount, Reason: "deposit", Ref: t.ID,
		}}); err != nil {
			return err
		}
	}
	return tx.Commit()
}
