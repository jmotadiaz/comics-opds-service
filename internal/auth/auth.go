package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	// BcryptCost balances security and speed on ARM64 Raspberry Pi 4.
	BcryptCost = 10
)

// HashPassword hashes a plaintext password with bcrypt.
func HashPassword(password string) (string, error) {
	if len(password) == 0 {
		return "", errors.New("password cannot be empty")
	}
	if len(password) > 72 {
		return "", errors.New("password exceeds 72 bytes bcrypt limit")
	}
	h, err := bcrypt.GenerateFromPassword([]byte(password), BcryptCost)
	if err != nil {
		return "", err
	}
	return string(h), nil
}

// VerifyPassword compares a plaintext password with a bcrypt hash.
func VerifyPassword(hash, password string) bool {
	if hash == "" || password == "" {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

// BasicAuthCache caches verified Basic Auth credentials in memory using a keyed HMAC
// so repeated requests from Panels (dozens of parallel thumbnails/pages) don't burn CPU on bcrypt.
type BasicAuthCache struct {
	mu     sync.RWMutex
	key    [32]byte
	hashes map[string]time.Time
	ttl    time.Duration
}

// NewBasicAuthCache creates an in-memory verification cache with the given TTL.
func NewBasicAuthCache(ttl time.Duration) *BasicAuthCache {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return &BasicAuthCache{
		key:    key,
		hashes: make(map[string]time.Time),
		ttl:    ttl,
	}
}

// Invalidate clears all cached verifications (called whenever credentials change).
func (c *BasicAuthCache) Invalidate() {
	c.mu.Lock()
	clear(c.hashes)
	c.mu.Unlock()
}

// Verify checks username and password against expectedUsername and bcryptHash using the cache.
func (c *BasicAuthCache) Verify(username, password, expectedUsername, bcryptHash string) bool {
	if expectedUsername == "" || bcryptHash == "" {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(username), []byte(expectedUsername)) != 1 {
		return false
	}

	token := c.digest(username, password, bcryptHash)
	now := time.Now()

	c.mu.RLock()
	exp, ok := c.hashes[token]
	c.mu.RUnlock()
	if ok && now.Before(exp) {
		return true
	}

	if !VerifyPassword(bcryptHash, password) {
		return false
	}

	c.mu.Lock()
	// Bound size defensively (only 1 user expected, so >64 entries shouldn't happen).
	if len(c.hashes) > 64 {
		clear(c.hashes)
	}
	c.hashes[token] = now.Add(c.ttl)
	c.mu.Unlock()
	return true
}

func (c *BasicAuthCache) digest(username, password, bcryptHash string) string {
	mac := hmac.New(sha256.New, c.key[:])
	mac.Write([]byte(username))
	mac.Write([]byte{0})
	mac.Write([]byte(password))
	mac.Write([]byte{0})
	mac.Write([]byte(bcryptHash))
	return hex.EncodeToString(mac.Sum(nil))
}

// SessionManager signs stateless HttpOnly cookies for the minimal Admin UI.
// Secret is ephemeral in RAM, so restarting the service cleanly invalidates sessions.
type SessionManager struct {
	mu         sync.RWMutex
	secret     [32]byte
	cookieName string
	ttl        time.Duration
	generation uint64
}

// NewSessionManager creates a new HMAC-SHA256 stateless cookie manager.
func NewSessionManager(cookieName string, ttl time.Duration) *SessionManager {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	if cookieName == "" {
		cookieName = "comic_opds_admin"
	}
	if ttl <= 0 {
		ttl = 12 * time.Hour
	}
	return &SessionManager{
		secret:     secret,
		cookieName: cookieName,
		ttl:        ttl,
		generation: 1,
	}
}

// InvalidateAll rotates the session generation, logging out all active admin sessions.
func (s *SessionManager) InvalidateAll() {
	s.mu.Lock()
	s.generation++
	s.mu.Unlock()
}

// SetSession sets a signed admin session cookie on the response.
func (s *SessionManager) SetSession(w http.ResponseWriter, r *http.Request, username string) {
	s.mu.RLock()
	gen := s.generation
	secret := s.secret
	s.mu.RUnlock()

	exp := time.Now().Add(s.ttl).Unix()
	payload := fmt.Sprintf("%s|%d|%d", username, gen, exp)
	sig := signPayload(secret[:], payload)
	val := base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + sig

	secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     s.cookieName,
		Value:    val,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   secure,
		MaxAge:   int(s.ttl.Seconds()),
	})
}

// ClearSession deletes the admin session cookie.
func (s *SessionManager) ClearSession(w http.ResponseWriter, r *http.Request) {
	secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     s.cookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   secure,
		MaxAge:   -1,
	})
}

// ValidateRequest validates the admin session cookie and returns the authenticated username.
func (s *SessionManager) ValidateRequest(r *http.Request, expectedUsername string) (string, bool) {
	cookie, err := r.Cookie(s.cookieName)
	if err != nil || cookie.Value == "" {
		return "", false
	}
	parts := strings.Split(cookie.Value, ".")
	if len(parts) != 2 {
		return "", false
	}
	rawPayload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", false
	}
	payload := string(rawPayload)

	s.mu.RLock()
	gen := s.generation
	secret := s.secret
	s.mu.RUnlock()

	expectedSig := signPayload(secret[:], payload)
	if !hmac.Equal([]byte(parts[1]), []byte(expectedSig)) {
		return "", false
	}

	fields := strings.Split(payload, "|")
	if len(fields) != 3 {
		return "", false
	}
	user := fields[0]
	tokenGen, err1 := strconv.ParseUint(fields[1], 10, 64)
	expUnix, err2 := strconv.ParseInt(fields[2], 10, 64)
	if err1 != nil || err2 != nil {
		return "", false
	}
	if tokenGen != gen || time.Now().Unix() > expUnix {
		return "", false
	}
	if subtle.ConstantTimeCompare([]byte(user), []byte(expectedUsername)) != 1 {
		return "", false
	}
	return user, true
}

func signPayload(secret []byte, payload string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
