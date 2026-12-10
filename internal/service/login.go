package service

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// Login prüft Passwort + TOTP-Code des einzigen Nutzers und bremst Angreifer aus.
//
// Schutzstufen:
//   - pro IP: nach 5 Fehlversuchen in 15 Minuten ist die IP 15 Minuten gesperrt
//   - global: nach 20 Fehlversuchen in einer Stunde sind alle Logins eine Stunde gesperrt
//   - ein TOTP-Code kann nur einmal verwendet werden
type Login struct {
	passwordHash []byte
	totpSecret   []byte

	mu           sync.Mutex
	failsByIP    map[string][]time.Time
	globalFails  []time.Time
	lastTOTPStep int64
}

const (
	ipMaxFails      = 5
	ipWindow        = 15 * time.Minute
	globalMaxFails  = 20
	globalWindow    = time.Hour
	totpPeriod      = 30
	totpDigits      = 6
	totpSkewInSteps = 1
)

// NewLogin erwartet den bcrypt-Hash Base64-kodiert (wegen der "$"-Zeichen in .env-Dateien)
// und das TOTP-Geheimnis als Base32.
func NewLogin(passwordHashB64, totpSecretB32 string) (*Login, error) {
	hash, err := base64.StdEncoding.DecodeString(passwordHashB64)
	if err != nil {
		return nil, fmt.Errorf("LOGIN_PASSWORD_HASH ist kein gültiges Base64: %w", err)
	}
	if _, err := bcrypt.Cost(hash); err != nil {
		return nil, fmt.Errorf("LOGIN_PASSWORD_HASH ist kein bcrypt-Hash: %w", err)
	}
	secret, err := decodeBase32(totpSecretB32)
	if err != nil {
		return nil, fmt.Errorf("TOTP_SECRET ist kein gültiges Base32: %w", err)
	}
	if len(secret) < 16 {
		return nil, fmt.Errorf("TOTP_SECRET ist zu kurz (mindestens 16 Byte)")
	}
	return &Login{
		passwordHash: hash,
		totpSecret:   secret,
		failsByIP:    make(map[string][]time.Time),
	}, nil
}

// HashPassword erzeugt den Wert für LOGIN_PASSWORD_HASH.
func HashPassword(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), 12)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(hash), nil
}

// Check gibt eine für den Nutzer lesbare Fehlermeldung zurück oder "" bei Erfolg.
func (l *Login) Check(ip, password, code string) string {
	now := time.Now()

	l.mu.Lock()
	if msg := l.blockedLocked(ip, now); msg != "" {
		l.mu.Unlock()
		slog.Warn("LOGIN_BLOCKED", "ip", ip)
		return msg
	}
	l.mu.Unlock()

	// bcrypt bewusst außerhalb des Locks: dauert ~250 ms.
	passwordOK := bcrypt.CompareHashAndPassword(l.passwordHash, []byte(password)) == nil

	l.mu.Lock()
	defer l.mu.Unlock()

	step, codeOK := l.verifyTOTP(strings.TrimSpace(code), now)
	if codeOK && step <= l.lastTOTPStep {
		codeOK = false // Code wurde schon einmal benutzt
	}

	if !passwordOK || !codeOK {
		l.failsByIP[ip] = append(l.failsByIP[ip], now)
		l.globalFails = append(l.globalFails, now)
		slog.Warn("LOGIN_FAILED", "ip", ip, "password_ok", passwordOK, "code_ok", codeOK)
		return "Passwort oder Code falsch."
	}

	l.lastTOTPStep = step
	delete(l.failsByIP, ip)
	slog.Info("LOGIN_OK", "ip", ip)
	return ""
}

func (l *Login) blockedLocked(ip string, now time.Time) string {
	l.globalFails = pruneOlder(l.globalFails, now.Add(-globalWindow))
	if len(l.globalFails) >= globalMaxFails {
		return "Zu viele Fehlversuche. Login ist vorübergehend gesperrt, bitte später erneut versuchen."
	}
	fails := pruneOlder(l.failsByIP[ip], now.Add(-ipWindow))
	if len(fails) == 0 {
		delete(l.failsByIP, ip)
	} else {
		l.failsByIP[ip] = fails
	}
	if len(fails) >= ipMaxFails {
		return "Zu viele Fehlversuche. Bitte in 15 Minuten erneut versuchen."
	}
	return ""
}

func pruneOlder(times []time.Time, cutoff time.Time) []time.Time {
	kept := times[:0]
	for _, t := range times {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	return kept
}

// verifyTOTP prüft den Code gegen das aktuelle Zeitfenster ±1 (RFC 6238, SHA-1, 6 Stellen).
func (l *Login) verifyTOTP(code string, now time.Time) (int64, bool) {
	if len(code) != totpDigits {
		return 0, false
	}
	current := now.Unix() / totpPeriod
	for delta := int64(-totpSkewInSteps); delta <= totpSkewInSteps; delta++ {
		step := current + delta
		if hmac.Equal([]byte(TOTPCode(l.totpSecret, step)), []byte(code)) {
			return step, true
		}
	}
	return 0, false
}

// TOTPCode berechnet den Code für einen Zeitschritt (RFC 4226 / 6238).
func TOTPCode(secret []byte, step int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	mac := hmac.New(sha1.New, secret)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	value := binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", value%1_000_000)
}

func decodeBase32(s string) ([]byte, error) {
	s = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), " ", ""))
	s = strings.TrimRight(s, "=")
	return base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(s)
}
