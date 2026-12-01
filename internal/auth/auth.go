// Package auth signs and verifies owner session tokens and review links, and
// hashes duck owners' passwords.
package auth

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Signer creates HMAC signatures with a server secret.
type Signer struct {
	key []byte
}

// NewSigner returns a Signer using secret as the HMAC key.
func NewSigner(secret []byte) Signer { return Signer{key: secret} }

// Sign returns a signature binding purpose to an expiry time.
func (s Signer) Sign(purpose string, expires int64) string {
	mac := hmac.New(sha256.New, s.key)
	fmt.Fprintf(mac, "%s|%d", purpose, expires)
	return hex.EncodeToString(mac.Sum(nil))
}

// Verify reports whether sig is valid for purpose and has not expired.
func (s Signer) Verify(purpose string, expires int64, sig string, now time.Time) bool {
	if now.Unix() > expires {
		return false
	}
	return hmac.Equal([]byte(s.Sign(purpose, expires)), []byte(sig))
}

const ownerPurpose = "owner-session"

func sessionPurpose(duckID string) string {
	if duckID == "" {
		return ownerPurpose
	}
	return "duck-session:" + duckID
}

// SessionToken returns a token, valid for ttl, that lets the owner of duckID
// manage that duck. The empty duckID is the site admin, whose tokens keep the
// original "exp.sig" format so existing logins stay valid; other ducks'
// tokens are "duckID.exp.sig".
func (s Signer) SessionToken(duckID string, now time.Time, ttl time.Duration) string {
	exp := now.Add(ttl).Unix()
	token := fmt.Sprintf("%d.%s", exp, s.Sign(sessionPurpose(duckID), exp))
	if duckID != "" {
		token = duckID + "." + token
	}
	return token
}

// VerifySessionToken returns the duck a valid, unexpired session token is for.
func (s Signer) VerifySessionToken(token string, now time.Time) (duckID string, ok bool) {
	parts := strings.Split(token, ".")
	switch len(parts) {
	case 2:
	case 3:
		duckID, parts = parts[0], parts[1:]
		if duckID == "" {
			return "", false
		}
	default:
		return "", false
	}
	exp, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return "", false
	}
	return duckID, s.Verify(sessionPurpose(duckID), exp, parts[1], now)
}

// PasswordMatches compares passwords in constant time.
func PasswordMatches(given, want string) bool {
	g := sha256.Sum256([]byte(given))
	w := sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(g[:], w[:]) == 1
}

const (
	hashScheme     = "pbkdf2-sha256"
	hashIterations = 600_000
	hashSaltBytes  = 16
	hashKeyBytes   = 32
)

// HashPassword returns a salted, slow hash of password for storage.
func HashPassword(password string) (string, error) {
	salt := make([]byte, hashSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, hashIterations, hashKeyBytes)
	if err != nil {
		return "", err
	}
	enc := base64.RawStdEncoding
	return fmt.Sprintf("%s$%d$%s$%s", hashScheme, hashIterations, enc.EncodeToString(salt), enc.EncodeToString(key)), nil
}

// CheckPassword reports whether password matches a hash from HashPassword.
func CheckPassword(password, hash string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 || parts[0] != hashScheme {
		return false
	}
	iterations, err := strconv.Atoi(parts[1])
	if err != nil || iterations < 1 {
		return false
	}
	enc := base64.RawStdEncoding
	salt, err1 := enc.DecodeString(parts[2])
	want, err2 := enc.DecodeString(parts[3])
	if err1 != nil || err2 != nil {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iterations, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}
