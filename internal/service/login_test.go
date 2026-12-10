package service

import (
	"testing"
	"time"
)

// Testvektor aus RFC 6238 Anhang B (SHA-1, Schlüssel "12345678901234567890").
func TestTOTPCodeRFC6238(t *testing.T) {
	secret := []byte("12345678901234567890")
	cases := map[int64]string{
		59:         "287082",
		1111111109: "081804",
		1234567890: "005924",
		2000000000: "279037",
	}
	for unix, want := range cases {
		if got := TOTPCode(secret, unix/30); got != want {
			t.Errorf("TOTP bei %d: got %s, want %s", unix, got, want)
		}
	}
}

func newTestLogin(t *testing.T) *Login {
	t.Helper()
	hash, err := HashPassword("richtig")
	if err != nil {
		t.Fatal(err)
	}
	// Base32 von "12345678901234567890"
	l, err := NewLogin(hash, "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestLoginSuccessAndReplay(t *testing.T) {
	l := newTestLogin(t)
	code := TOTPCode(l.totpSecret, time.Now().Unix()/30)
	if msg := l.Check("1.2.3.4", "richtig", code); msg != "" {
		t.Fatalf("erwarteter Erfolg, bekam %q", msg)
	}
	if msg := l.Check("1.2.3.4", "richtig", code); msg == "" {
		t.Fatal("derselbe TOTP-Code darf nicht zweimal funktionieren")
	}
}

func TestLoginLockoutPerIP(t *testing.T) {
	l := newTestLogin(t)
	for i := 0; i < ipMaxFails; i++ {
		l.Check("5.6.7.8", "falsch", "000000")
	}
	code := TOTPCode(l.totpSecret, time.Now().Unix()/30)
	if msg := l.Check("5.6.7.8", "richtig", code); msg == "" {
		t.Fatal("gesperrte IP darf sich nicht anmelden")
	}
	if msg := l.Check("9.9.9.9", "richtig", code); msg != "" {
		t.Fatalf("andere IP sollte sich anmelden können, bekam %q", msg)
	}
}

func TestSigner(t *testing.T) {
	s := NewSigner("geheim")
	signed := s.Sign("admin.123")
	if v, ok := s.Verify(signed); !ok || v != "admin.123" {
		t.Fatalf("Verify fehlgeschlagen: %q %v", v, ok)
	}
	if _, ok := s.Verify(signed + "x"); ok {
		t.Fatal("manipulierte Signatur akzeptiert")
	}
	if _, ok := NewSigner("anders").Verify(signed); ok {
		t.Fatal("fremder Schlüssel akzeptiert")
	}
}

func TestPKCERFCVector(t *testing.T) {
	got := PKCEChallengeS256("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk")
	want := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}
