package api

import (
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cryptoex/internal/auth"
	"cryptoex/internal/db"
	"cryptoex/internal/store"

	"github.com/gorilla/websocket"
)

func TestLogoutEndsOnlyThisSession(t *testing.T) {
	srv := newTestServer(t)
	first, userID := register(t, srv, "logout@test.com")
	second, err := srv.auth.Issue(userID, "user") // a login on another device
	if err != nil {
		t.Fatal(err)
	}
	mine, cleanup := dialWS(t, srv, first)
	defer cleanup()
	other, cleanupOther := dialWS(t, srv, second)
	defer cleanupOther()
	time.Sleep(100 * time.Millisecond) // let both connections register

	if w := do(t, srv, "POST", "/api/auth/logout", first, ""); w.Code != http.StatusNoContent {
		t.Fatalf("logout = %d %s", w.Code, w.Body)
	}
	if w := do(t, srv, "GET", "/api/me", first, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("token still works after logout: %d", w.Code)
	}
	if w := do(t, srv, "GET", "/api/me", second, ""); w.Code != http.StatusOK {
		t.Errorf("logout ended another session: %d", w.Code)
	}

	var ce *websocket.CloseError
	_ = mine.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := mine.ReadMessage(); !errors.As(err, &ce) || ce.Code != websocket.ClosePolicyViolation {
		t.Errorf("socket of the ended session: %v, want close code %d", err, websocket.ClosePolicyViolation)
	}
	_ = other.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, _, err := other.ReadMessage(); errors.As(err, &ce) {
		t.Errorf("socket of the other session was closed: %v", err)
	}
	if w := do(t, srv, "POST", "/api/auth/logout", "", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("logout without a token = %d, want 401", w.Code)
	}
}

func TestRevocationCannotBeDodged(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	st := store.New(conn)
	newManager := func() *auth.Manager {
		t.Helper()
		m := auth.NewManager("test-secret", 1)
		if err := m.UseRevocations(st); err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := newManager()
	token, err := m.Issue(1, "user")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Revoke(token); err != nil {
		t.Fatal(err)
	}
	restarted := newManager()

	// The last base64 character of the signature carries two unused bits, so up
	// to four spellings of the same token carry a valid signature.
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	last := len(token) - 1
	group := strings.IndexByte(alphabet, token[last]) &^ 3
	for i := 0; i < 4; i++ {
		spelled := token[:last] + string(alphabet[group+i])
		for name, mgr := range map[string]*auth.Manager{"same process": m, "after restart": restarted} {
			if _, _, err := mgr.Parse(spelled); err == nil {
				t.Errorf("%s: revoked token accepted (spelling %d)", name, i)
			}
		}
	}
}
