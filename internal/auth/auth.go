package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/scrypt"

	"github.com/Xiao215/pi-dash/internal/store"
)

const (
	Cookie        = "pidash_session"
	SessionDays   = 30
	MaxFailures   = 5
	FailureWindow = 300

	scryptN = 1 << 14
	scryptR = 8
	scryptP = 1
)

var (
	failMu   sync.Mutex
	failures = map[string][]float64{}
)

func nowSec() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

// HashPassword hashes password using scrypt in the exact format compatible with Python pi-dash.
func HashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk, err := scrypt.Key([]byte(password), salt, scryptN, scryptR, scryptP, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("scrypt$%d$%d$%d$%s$%s",
		scryptN, scryptR, scryptP,
		base64.StdEncoding.EncodeToString(salt),
		base64.StdEncoding.EncodeToString(dk),
	), nil
}

// VerifyPassword verifies a plaintext password against a stored scrypt$N$R$P$salt$digest hash.
func VerifyPassword(password, stored string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 6 || parts[0] != "scrypt" {
		return false
	}
	n, err1 := strconv.Atoi(parts[1])
	r, err2 := strconv.Atoi(parts[2])
	p, err3 := strconv.Atoi(parts[3])
	salt, err4 := base64.StdEncoding.DecodeString(parts[4])
	digest, err5 := base64.StdEncoding.DecodeString(parts[5])
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil || len(digest) == 0 {
		return false
	}
	got, err := scrypt.Key([]byte(password), salt, n, r, p, len(digest))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, digest) == 1
}

func tokenKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// NewSession creates a 30-day session token and stores only its SHA-256 hash in state.json.
func NewSession() string {
	buf := make([]byte, 32)
	_, _ = rand.Read(buf)
	token := base64.RawURLEncoding.EncodeToString(buf)
	now := nowSec()
	store.EditState(func(st map[string]any) {
		old := store.MapVal(st, "sessions")
		sessions := make(map[string]any, len(old)+1)
		for k, v := range old {
			if exp, ok := v.(float64); ok && exp > now {
				sessions[k] = exp
			}
		}
		sessions[tokenKey(token)] = now + float64(SessionDays*86400)
		st["sessions"] = sessions
	})
	return token
}

// ValidSession reports whether token corresponds to an unexpired session.
func ValidSession(token string) bool {
	if token == "" {
		return false
	}
	sessions := store.MapVal(store.LoadState(), "sessions")
	exp := store.Float64Val(sessions, tokenKey(token))
	return exp > nowSec()
}

// EndSession removes the session for token.
func EndSession(token string) {
	if token == "" {
		return
	}
	store.EditState(func(st map[string]any) {
		if sessions, ok := st["sessions"].(map[string]any); ok {
			delete(sessions, tokenKey(token))
		}
	})
}

// LockedOut reports whether addr has hit MaxFailures within FailureWindow seconds.
func LockedOut(addr string) bool {
	now := nowSec()
	failMu.Lock()
	defer failMu.Unlock()
	old := failures[addr]
	delete(failures, addr)
	var recent []float64
	for _, t := range old {
		if now-t < FailureWindow {
			recent = append(recent, t)
		}
	}
	if len(recent) > 0 {
		failures[addr] = recent
	}
	return len(recent) >= MaxFailures
}

// RecordFailure records a failed login attempt for addr.
func RecordFailure(addr string) {
	failMu.Lock()
	failures[addr] = append(failures[addr], nowSec())
	failMu.Unlock()
}

// ClearFailures clears login failure tracking for addr.
func ClearFailures(addr string) {
	failMu.Lock()
	delete(failures, addr)
	failMu.Unlock()
}
