package store

// RevokeSession records a revoked session until its token expires, and drops
// records whose tokens have expired already.
func (s *Store) RevokeSession(key string, expires int64) error {
	if _, err := s.db.Exec(`DELETE FROM revoked_sessions WHERE expires_at < unixepoch()`); err != nil {
		return err
	}
	_, err := s.db.Exec(`INSERT INTO revoked_sessions(key,expires_at) VALUES(?,?) ON CONFLICT(key) DO NOTHING`, key, expires)
	return err
}

// RevokedSessions returns the sessions whose revocation still matters at now.
func (s *Store) RevokedSessions(now int64) (map[string]int64, error) {
	rows, err := s.db.Query(`SELECT key,expires_at FROM revoked_sessions WHERE expires_at >= ?`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var key string
		var exp int64
		if err := rows.Scan(&key, &exp); err != nil {
			return nil, err
		}
		out[key] = exp
	}
	return out, rows.Err()
}
