package handler

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mr-monika/mcp-connectors/internal/service"
)

const (
	testBase     = "https://mcp.example.de"
	testClientID = "claude"
	testRedirect = "https://claude.ai/api/mcp/auth_callback"
	totpB32      = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" // "12345678901234567890"
)

// Diese Tests decken den Teil des OAuth-Flusses ab, der ohne Datenbank läuft:
// Anfrageprüfung, Login-Formular, Passwort+TOTP und Ausgabe des Autorisierungscodes.
func newTestOAuthHandler(t *testing.T) (*OAuthHandler, *service.OAuth) {
	t.Helper()
	hash, err := service.HashPassword("richtiges-passwort")
	if err != nil {
		t.Fatal(err)
	}
	login, err := service.NewLogin(hash, totpB32)
	if err != nil {
		t.Fatal(err)
	}
	pages, err := NewPages("../../templates")
	if err != nil {
		t.Fatal(err)
	}
	o := service.NewOAuth(nil, testClientID, strings.Repeat("s", 40), []string{testRedirect},
		map[string]string{testBase + "/mail": "mail", testBase + "/data": "data"})
	return NewOAuthHandler(testBase, o, login, pages, map[string]string{"mail": "E-Mail"}), o
}

func authorizeURL(mod func(url.Values)) string {
	v := url.Values{
		"client_id":             {testClientID},
		"redirect_uri":          {testRedirect},
		"response_type":         {"code"},
		"state":                 {"xyz"},
		"code_challenge":        {service.PKCEChallengeS256("verifier-verifier-verifier-verifier-verifier")},
		"code_challenge_method": {"S256"},
		"resource":              {testBase + "/mail"},
	}
	if mod != nil {
		mod(v)
	}
	return "/authorize?" + v.Encode()
}

func TestAuthorizeRejectsForeignRedirect(t *testing.T) {
	h, _ := newTestOAuthHandler(t)
	rec := httptest.NewRecorder()
	h.Authorize(rec, httptest.NewRequest(http.MethodGet, authorizeURL(func(v url.Values) {
		v.Set("redirect_uri", "https://evil.example/cb")
	}), nil))
	if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
		t.Fatalf("fremde redirect_uri muss ohne Weiterleitung abgelehnt werden: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestAuthorizeRequiresPKCE(t *testing.T) {
	h, _ := newTestOAuthHandler(t)
	rec := httptest.NewRecorder()
	h.Authorize(rec, httptest.NewRequest(http.MethodGet, authorizeURL(func(v url.Values) {
		v.Del("code_challenge")
	}), nil))
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusFound || !strings.Contains(loc, "error=invalid_request") {
		t.Fatalf("PKCE muss Pflicht sein: %d %q", rec.Code, loc)
	}
}

func TestAuthorizeUnknownResource(t *testing.T) {
	h, _ := newTestOAuthHandler(t)
	rec := httptest.NewRecorder()
	h.Authorize(rec, httptest.NewRequest(http.MethodGet, authorizeURL(func(v url.Values) {
		v.Set("resource", "https://evil.example/mail")
	}), nil))
	if !strings.Contains(rec.Header().Get("Location"), "error=invalid_target") {
		t.Fatalf("fremde resource muss abgelehnt werden: %q", rec.Header().Get("Location"))
	}
}

func TestAuthorizeLoginFlow(t *testing.T) {
	h, o := newTestOAuthHandler(t)

	rec := httptest.NewRecorder()
	h.Authorize(rec, httptest.NewRequest(http.MethodGet, authorizeURL(nil), nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "E-Mail") {
		t.Fatalf("Login-Seite erwartet: %d", rec.Code)
	}
	body := rec.Body.String()
	i := strings.Index(body, `name="pending_id" value="`)
	if i < 0 {
		t.Fatal("pending_id fehlt im Formular")
	}
	rest := body[i+len(`name="pending_id" value="`):]
	pendingID := rest[:strings.Index(rest, `"`)]

	post := func(pw, code string) *httptest.ResponseRecorder {
		form := url.Values{"pending_id": {pendingID}, "password": {pw}, "code": {code}}
		req := httptest.NewRequest(http.MethodPost, "/authorize", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = "203.0.113.7:1234"
		rec := httptest.NewRecorder()
		h.AuthorizeSubmit(rec, req)
		return rec
	}

	if rec := post("falsch", "000000"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("falsches Passwort muss 401 liefern: %d", rec.Code)
	}

	secret := []byte("12345678901234567890")
	code := service.TOTPCode(secret, time.Now().Unix()/30)
	rec = post("richtiges-passwort", code)
	if rec.Code != http.StatusFound {
		t.Fatalf("Weiterleitung erwartet: %d %s", rec.Code, rec.Body.String())
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(loc.String(), testRedirect) || loc.Query().Get("state") != "xyz" ||
		loc.Query().Get("code") == "" || loc.Query().Get("iss") != testBase {
		t.Fatalf("Redirect unvollständig: %s", loc)
	}

	// Die Anfrage ist verbraucht: ein zweites Absenden darf keinen weiteren Code liefern.
	if _, ok := o.GetPending(pendingID); ok {
		t.Fatal("pending_id darf nach Erfolg nicht mehr gültig sein")
	}
}

func TestClientIPUsesLastForwardedFor(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Forwarded-For", "1.1.1.1, 198.51.100.9")
	req.Header.Set("X-Real-IP", "6.6.6.6")
	if ip := ClientIP(req); ip != "198.51.100.9" {
		t.Fatalf("got %s", ip)
	}
}
