package api

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"cryptoex/internal/auth"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
)

// The token is only checked during the handshake, so the server has to end the
// connection itself when that token expires.
func TestWSClosesWhenTokenExpires(t *testing.T) {
	srv := newTestServer(t)
	const secret = "ws-expiry-test-secret-0123456789abcdef"
	srv.auth = auth.NewManager(secret, 1)
	srv.Router = srv.routes()
	exp := time.Now().Add(2 * time.Second)
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": strconv.Itoa(1), "role": "user", "exp": exp.Unix(),
	}).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	conn, cleanup := dialWS(t, srv, token)
	defer cleanup()
	anon, cleanupAnon := dialWS(t, srv, "")
	defer cleanupAnon()

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _, err = conn.ReadMessage()
	var ce *websocket.CloseError
	if !errors.As(err, &ce) || ce.Code != websocket.ClosePolicyViolation {
		t.Fatalf("err = %v, want close code %d at token expiry", err, websocket.ClosePolicyViolation)
	}
	if time.Now().Before(exp.Truncate(time.Second)) {
		t.Error("closed before the token expired")
	}

	// Anonymous connections carry no private data and stay open.
	_ = anon.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, _, err := anon.ReadMessage(); errors.As(err, &ce) {
		t.Errorf("anonymous connection was closed: %v", err)
	}
}
