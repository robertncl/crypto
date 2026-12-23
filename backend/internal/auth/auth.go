// Package auth handles password hashing and stateless JWT access tokens.
package auth

import (
	"errors"
	"strconv"
	"time"

	"cryptoex/internal/models"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

var ErrInvalidToken = errors.New("invalid token")

// MinPasswordLen and MaxPasswordLen bound accepted passwords. bcrypt only uses
// the first 72 bytes (and rejects longer input), so longer passwords are
// refused up front rather than failing or being silently truncated.
const (
	MinPasswordLen = 8
	MaxPasswordLen = 72
)

// dummyHash is a bcrypt hash (DefaultCost) of a discarded random secret. It is
// a constant rather than computed at runtime so the first unknown-email login
// is not slower than later ones, and so it can never be silently empty (a
// compare against an empty hash returns instantly).
var dummyHash = []byte("$2a$10$tPqNuQwUMDT2IwqAwUHBVuKvCuLxDmT5wWtGPJAZ2IWNhdyrfwLou")

// SpendPasswordCheck runs a bcrypt comparison against a dummy hash and discards
// the result. Login calls it when no account matches, so a miss costs the same
// time as a wrong password and response timing does not reveal which emails
// are registered.
func SpendPasswordCheck(pw string) {
	if len(pw) > MaxPasswordLen {
		pw = pw[:MaxPasswordLen]
	}
	_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(pw))
}

// HashPassword returns a bcrypt hash of the plaintext password.
func HashPassword(pw string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	return string(b), err
}

// CheckPassword reports whether pw matches the stored bcrypt hash.
func CheckPassword(hash, pw string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)) == nil
}

// Claims is the JWT payload: the subject is the user id, with a role for
// coarse authorization.
type Claims struct {
	Role string `json:"role"`
	jwt.RegisteredClaims
}

// Manager issues and verifies tokens with a shared HMAC secret.
type Manager struct {
	secret  []byte
	ttl     time.Duration
	revoked revocations
}

func NewManager(secret string, ttlHours int) *Manager {
	return &Manager{secret: []byte(secret), ttl: time.Duration(ttlHours) * time.Hour,
		revoked: revocations{byKey: map[string]int64{}}}
}

// Issue creates a signed token for the given user.
func (m *Manager) Issue(userID int64, role string) (string, error) {
	now := time.Now()
	claims := Claims{
		Role: role,
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        uuid.NewString(), // keeps two logins in one second distinct
			Subject:   strconv.FormatInt(userID, 10),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(m.ttl)),
		},
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(m.secret)
}

// Parse validates a token's signature and expiry, checks it was not revoked, and returns the user id and role.
// Only HS256 (the algorithm Issue uses) is accepted, and a token without an
// expiry is rejected rather than treated as never-expiring.
func (m *Manager) Parse(tokenStr string) (userID int64, role string, err error) {
	userID, role, _, err = m.ParseWithExpiry(tokenStr)
	return userID, role, err
}

// ParseWithExpiry is Parse that also returns when the token expires. Long-lived
// connections, which are authenticated only once, use it to end the session on
// time.
func (m *Manager) ParseWithExpiry(tokenStr string) (userID int64, role string, expires time.Time, err error) {
	claims := &Claims{}
	tok, err := jwt.ParseWithClaims(tokenStr, claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, ErrInvalidToken
		}
		return m.secret, nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithExpirationRequired())
	if err != nil || !tok.Valid {
		return 0, "", time.Time{}, ErrInvalidToken
	}
	id, err := strconv.ParseInt(claims.Subject, 10, 64)
	if err != nil {
		return 0, "", time.Time{}, ErrInvalidToken
	}
	// Service accounts (the market-maker bot) drive the engines in-process and
	// never hold API sessions. Refusing their tokens here — for REST and the
	// WebSocket alike — also invalidates any bot token issued before bot login
	// was disabled (older builds used a guessable bot password).
	if claims.Role == models.RoleBot {
		return 0, "", time.Time{}, ErrInvalidToken
	}
	if m.Revoked(SessionKey(tokenStr)) {
		return 0, "", time.Time{}, ErrInvalidToken
	}
	return id, claims.Role, claims.ExpiresAt.Time, nil
}
