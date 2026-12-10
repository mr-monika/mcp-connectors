package handler

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/mr-monika/mcp-connectors/internal/service"
)

// OAuthHandler stellt die OAuth-Endpunkte für claude.ai bereit.
type OAuthHandler struct {
	baseURL    string
	oauth      *service.OAuth
	login      *service.Login
	pages      *Pages
	connectors map[string]string // Zielgruppe -> Anzeigename
}

func NewOAuthHandler(baseURL string, oauth *service.OAuth, login *service.Login, pages *Pages, connectors map[string]string) *OAuthHandler {
	return &OAuthHandler{baseURL: baseURL, oauth: oauth, login: login, pages: pages, connectors: connectors}
}

// AuthServerMetadata: RFC 8414.
func (h *OAuthHandler) AuthServerMetadata(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         h.baseURL,
		"authorization_endpoint":                         h.baseURL + "/authorize",
		"token_endpoint":                                 h.baseURL + "/token",
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"client_secret_post", "client_secret_basic"},
		"authorization_response_iss_parameter_supported": true,
	})
}

// ResourceMetadata: RFC 9728, ein Dokument pro Connector.
func (h *OAuthHandler) ResourceMetadata(path, name string) http.Handler {
	return auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               h.baseURL + path,
		AuthorizationServers:   []string{h.baseURL},
		BearerMethodsSupported: []string{"header"},
		ResourceName:           name,
	})
}

type loginPage struct {
	Title     string
	Connector string
	PendingID string
	Error     string
	Action    string
}

// Authorize (GET) prüft die Anfrage und zeigt das Login-Formular.
func (h *OAuthHandler) Authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	redirectURI := q.Get("redirect_uri")
	// Ohne gültigen Client und Redirect-URI wird NICHT weitergeleitet (Schutz vor Open Redirect).
	if err := h.oauth.ValidateRedirect(q.Get("client_id"), redirectURI); err != nil {
		slog.Warn("AUTHORIZE_REJECTED", "ip", ClientIP(r), "reason", err.Error())
		h.pages.Error(w, http.StatusBadRequest, "Ungültige Anmeldeanfrage: "+err.Error())
		return
	}
	state := q.Get("state")
	fail := func(code, desc string) {
		redirectWithParams(w, r, redirectURI, url.Values{"error": {code}, "error_description": {desc}, "state": {state}, "iss": {h.baseURL}})
	}
	if q.Get("response_type") != "code" {
		fail("unsupported_response_type", "nur response_type=code")
		return
	}
	if q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256" {
		fail("invalid_request", "PKCE mit S256 ist Pflicht")
		return
	}
	aud, err := h.oauth.AudienceFor(q.Get("resource"))
	if err != nil {
		fail("invalid_target", err.Error())
		return
	}
	id, err := h.oauth.StartPending(service.AuthRequest{
		RedirectURI:   redirectURI,
		State:         state,
		CodeChallenge: q.Get("code_challenge"),
		Audience:      aud,
	})
	if err != nil {
		slog.Error("Anmeldeanfrage anlegen", "err", err)
		h.pages.Error(w, http.StatusInternalServerError, "Interner Fehler")
		return
	}
	h.pages.Render(w, http.StatusOK, "login.html", loginPage{
		Title: "Claude verbinden", Connector: h.connectorName(aud), PendingID: id, Action: "/authorize",
	})
}

func (h *OAuthHandler) connectorName(aud string) string {
	if aud == service.AudienceAll {
		return "alle Connectors"
	}
	if n, ok := h.connectors[aud]; ok {
		return n
	}
	return aud
}

// AuthorizeSubmit (POST) prüft Passwort + Code und leitet mit Autorisierungscode zurück.
func (h *OAuthHandler) AuthorizeSubmit(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		h.pages.Error(w, http.StatusBadRequest, "Ungültiges Formular")
		return
	}
	pendingID := r.PostForm.Get("pending_id")
	req, ok := h.oauth.GetPending(pendingID)
	if !ok {
		h.pages.Error(w, http.StatusBadRequest, "Die Anmeldeanfrage ist abgelaufen. Bitte in claude.ai erneut auf „Verbinden“ klicken.")
		return
	}
	if msg := h.login.Check(ClientIP(r), r.PostForm.Get("password"), r.PostForm.Get("code")); msg != "" {
		h.pages.Render(w, http.StatusUnauthorized, "login.html", loginPage{
			Title: "Claude verbinden", Connector: h.connectorName(req.Audience), PendingID: pendingID, Error: msg, Action: "/authorize",
		})
		return
	}
	done, code, err := h.oauth.CompletePending(pendingID)
	if err != nil {
		h.pages.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	slog.Info("AUTHORIZE_OK", "ip", ClientIP(r), "audience", done.Audience)
	redirectWithParams(w, r, done.RedirectURI, url.Values{"code": {code}, "state": {done.State}, "iss": {h.baseURL}})
}

func redirectWithParams(w http.ResponseWriter, r *http.Request, target string, params url.Values) {
	u, err := url.Parse(target)
	if err != nil {
		http.Error(w, "ungültige redirect_uri", http.StatusBadRequest)
		return
	}
	q := u.Query()
	for k, vs := range params {
		for _, v := range vs {
			if v != "" {
				q.Set(k, v)
			}
		}
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func tokenError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

// Token: RFC 6749 Abschnitt 4.1.3 und 6.
func (h *OAuthHandler) Token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		tokenError(w, http.StatusBadRequest, "invalid_request", "Formular unlesbar")
		return
	}
	clientID, clientSecret, hasBasic := r.BasicAuth()
	if hasBasic {
		// RFC 6749 2.3.1: Basic-Credentials sind form-urlencoded.
		if v, err := url.QueryUnescape(clientID); err == nil {
			clientID = v
		}
		if v, err := url.QueryUnescape(clientSecret); err == nil {
			clientSecret = v
		}
	} else {
		clientID = r.PostForm.Get("client_id")
		clientSecret = r.PostForm.Get("client_secret")
	}
	if err := h.oauth.CheckClient(clientID, clientSecret); err != nil {
		// Nur Längen und ob die ID passt loggen, nie die Werte selbst.
		slog.Warn("TOKEN_CLIENT_REJECTED", "ip", ClientIP(r), "basic_auth", hasBasic,
			"client_id_ok", service.ConstantTimeEqual(clientID, h.oauth.ClientID()),
			"client_id_len", len(clientID), "secret_len", len(clientSecret))
		w.Header().Set("WWW-Authenticate", `Basic realm="token"`)
		tokenError(w, http.StatusUnauthorized, "invalid_client", "Client-Zugangsdaten falsch")
		return
	}

	var (
		pair *service.TokenPair
		err  error
	)
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		pair, err = h.oauth.ExchangeCode(r.Context(), r.PostForm.Get("code"), r.PostForm.Get("redirect_uri"),
			r.PostForm.Get("code_verifier"), r.PostForm.Get("resource"))
	case "refresh_token":
		pair, err = h.oauth.Refresh(r.Context(), r.PostForm.Get("refresh_token"), r.PostForm.Get("resource"))
	default:
		tokenError(w, http.StatusBadRequest, "unsupported_grant_type", "nur authorization_code und refresh_token")
		return
	}
	if errors.Is(err, service.ErrInvalidGrant) {
		slog.Warn("TOKEN_GRANT_REJECTED", "ip", ClientIP(r), "grant", r.PostForm.Get("grant_type"))
		tokenError(w, http.StatusBadRequest, "invalid_grant", "Code oder Token ungültig oder abgelaufen")
		return
	}
	if err != nil {
		slog.Error("Token ausstellen", "err", err)
		tokenError(w, http.StatusInternalServerError, "server_error", "interner Fehler")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  pair.AccessToken,
		"token_type":    "Bearer",
		"expires_in":    pair.ExpiresIn,
		"refresh_token": pair.RefreshToken,
	})
}

// Verifier liefert die Token-Prüfung für einen Connector.
func (h *OAuthHandler) Verifier(audience string) auth.TokenVerifier {
	return func(ctx context.Context, token string, r *http.Request) (*auth.TokenInfo, error) {
		exp, err := h.oauth.VerifyAccess(ctx, token, audience)
		if errors.Is(err, service.ErrInvalidGrant) {
			return nil, auth.ErrInvalidToken
		}
		if err != nil {
			return nil, err
		}
		return &auth.TokenInfo{Expiration: exp, UserID: "owner"}, nil
	}
}
