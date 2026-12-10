package service

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
)

// Box verschlüsselt kleine Geheimnisse (z. B. den Microsoft-Refresh-Token) mit AES-256-GCM.
type Box struct {
	aead cipher.AEAD
}

// NewBox erwartet einen 32-Byte-Schlüssel als Hex-String (64 Zeichen).
func NewBox(keyHex string) (*Box, error) {
	key, err := hex.DecodeString(keyHex)
	if err != nil {
		return nil, fmt.Errorf("ENCRYPTION_KEY ist kein gültiger Hex-String: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("ENCRYPTION_KEY muss 32 Byte (64 Hex-Zeichen) lang sein, ist aber %d Byte", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

func (b *Box) Seal(plain []byte) ([]byte, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return b.aead.Seal(nonce, nonce, plain, nil), nil
}

func (b *Box) Open(sealed []byte) ([]byte, error) {
	n := b.aead.NonceSize()
	if len(sealed) < n {
		return nil, errors.New("verschlüsselte Daten zu kurz")
	}
	return b.aead.Open(nil, sealed[:n], sealed[n:], nil)
}

// RandomToken liefert einen URL-sicheren Zufallsstring mit nBytes Entropie.
func RandomToken(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// HashToken: Tokens werden nur als SHA-256 gespeichert. Bei 32 Byte Zufall reicht ein
// schneller Hash; ein Datenbank-Leak verrät so keine gültigen Tokens.
func HashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// ConstantTimeEqual vergleicht Strings ohne Timing-Leck.
func ConstantTimeEqual(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return hmac.Equal(ha[:], hb[:])
}

// PKCEChallengeS256 berechnet BASE64URL(SHA256(verifier)) nach RFC 7636.
func PKCEChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// Signer erzeugt und prüft HMAC-signierte Werte (z. B. für das Admin-Cookie).
type Signer struct {
	key []byte
}

func NewSigner(secret string) *Signer {
	return &Signer{key: []byte(secret)}
}

func (s *Signer) Sign(value string) string {
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(value))
	return value + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// Verify gibt den ursprünglichen Wert zurück, wenn die Signatur stimmt.
func (s *Signer) Verify(signed string) (string, bool) {
	for i := len(signed) - 1; i >= 0; i-- {
		if signed[i] != '.' {
			continue
		}
		value := signed[:i]
		if hmac.Equal([]byte(s.Sign(value)), []byte(signed)) {
			return value, true
		}
		return "", false
	}
	return "", false
}
