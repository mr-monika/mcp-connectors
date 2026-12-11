package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mr-monika/mcp-connectors/internal/repo"
)

// Microsoft verwaltet die Verbindung zum privaten Microsoft-Konto (Outlook + OneDrive)
// über Microsoft Graph. Gespeichert wird nur der verschlüsselte Refresh-Token.
type Microsoft struct {
	q            *repo.Queries
	box          *Box
	clientID     string
	clientSecret string
	redirectURI  string
	http         *http.Client
	stream       *http.Client // ohne Gesamt-Timeout, für große Downloads (Abbruch über ctx)

	mu          sync.Mutex
	accessToken string
	accessExp   time.Time
}

const (
	msAuthority = "https://login.microsoftonline.com/consumers/oauth2/v2.0"
	graphBase   = "https://graph.microsoft.com/v1.0"
	msScopes    = "offline_access User.Read Mail.ReadWrite Mail.Send Files.ReadWrite"
)

var ErrMSNotConnected = errors.New("Microsoft-Konto ist nicht verbunden. Bitte unter /admin mit Microsoft verbinden")

func NewMicrosoft(q *repo.Queries, box *Box, clientID, clientSecret, redirectURI string) *Microsoft {
	return &Microsoft{
		q:            q,
		box:          box,
		clientID:     clientID,
		clientSecret: clientSecret,
		redirectURI:  redirectURI,
		http:         &http.Client{Timeout: 60 * time.Second},
		stream:       &http.Client{Transport: streamTransport()},
	}
}

func (m *Microsoft) Configured() bool {
	return m.clientID != "" && m.clientSecret != ""
}

// AuthURL baut den Link zur Microsoft-Anmeldung (mit PKCE).
func (m *Microsoft) AuthURL(state, codeChallenge string) string {
	v := url.Values{}
	v.Set("client_id", m.clientID)
	v.Set("response_type", "code")
	v.Set("redirect_uri", m.redirectURI)
	v.Set("response_mode", "query")
	v.Set("scope", msScopes)
	v.Set("state", state)
	v.Set("code_challenge", codeChallenge)
	v.Set("code_challenge_method", "S256")
	v.Set("prompt", "select_account")
	return msAuthority + "/authorize?" + v.Encode()
}

type msTokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int64  `json:"expires_in"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func (m *Microsoft) tokenRequest(ctx context.Context, form url.Values) (*msTokenResponse, error) {
	form.Set("client_id", m.clientID)
	form.Set("client_secret", m.clientSecret)
	form.Set("scope", msScopes)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, msAuthority+"/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := m.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Microsoft-Token-Anfrage: %w", err)
	}
	defer resp.Body.Close()
	var tr msTokenResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tr); err != nil {
		return nil, fmt.Errorf("Microsoft-Token-Antwort unlesbar (HTTP %d): %w", resp.StatusCode, err)
	}
	if tr.Error != "" || resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Microsoft lehnt ab: %s %s", tr.Error, firstLine(tr.ErrorDescription))
	}
	return &tr, nil
}

// Connect löst den Code aus dem Microsoft-Callback ein und speichert die Verbindung.
func (m *Microsoft) Connect(ctx context.Context, code, verifier string) (string, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", m.redirectURI)
	form.Set("code_verifier", verifier)
	tr, err := m.tokenRequest(ctx, form)
	if err != nil {
		return "", err
	}
	if tr.RefreshToken == "" {
		return "", errors.New("Microsoft hat keinen Refresh-Token geliefert (offline_access fehlt?)")
	}

	m.mu.Lock()
	m.accessToken = tr.AccessToken
	m.accessExp = time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second)
	m.mu.Unlock()

	var me struct {
		Mail              string `json:"mail"`
		UserPrincipalName string `json:"userPrincipalName"`
	}
	if err := m.GraphJSON(ctx, http.MethodGet, "/me?$select=mail,userPrincipalName", nil, &me); err != nil {
		return "", fmt.Errorf("Profil abrufen: %w", err)
	}
	email := me.Mail
	if email == "" {
		email = me.UserPrincipalName
	}
	if err := m.storeRefreshToken(ctx, email, tr.RefreshToken); err != nil {
		return "", err
	}
	return email, nil
}

func (m *Microsoft) storeRefreshToken(ctx context.Context, email, refreshToken string) error {
	sealed, err := m.box.Seal([]byte(refreshToken))
	if err != nil {
		return err
	}
	return m.q.UpsertMSAccount(ctx, repo.UpsertMSAccountParams{Email: email, RefreshTokenEnc: sealed})
}

// Status gibt die verbundene Adresse zurück ("" wenn nicht verbunden).
func (m *Microsoft) Status(ctx context.Context) (string, error) {
	acc, err := m.q.GetMSAccount(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return acc.Email, nil
}

func (m *Microsoft) Disconnect(ctx context.Context) error {
	m.mu.Lock()
	m.accessToken = ""
	m.accessExp = time.Time{}
	m.mu.Unlock()
	return m.q.DeleteMSAccount(ctx)
}

// token liefert einen gültigen Access-Token und erneuert ihn bei Bedarf.
func (m *Microsoft) token(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.accessToken != "" && time.Until(m.accessExp) > 2*time.Minute {
		return m.accessToken, nil
	}
	acc, err := m.q.GetMSAccount(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrMSNotConnected
	}
	if err != nil {
		return "", err
	}
	plain, err := m.box.Open(acc.RefreshTokenEnc)
	if err != nil {
		return "", fmt.Errorf("gespeicherten Microsoft-Token entschlüsseln: %w", err)
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", string(plain))
	tr, err := m.tokenRequest(ctx, form)
	if err != nil {
		slog.Error("Microsoft-Token erneuern fehlgeschlagen", "err", err)
		return "", fmt.Errorf("%w. Falls das bleibt: unter /admin neu mit Microsoft verbinden", err)
	}
	// Microsoft rotiert Refresh-Tokens: den neuen immer speichern.
	if tr.RefreshToken != "" {
		if err := m.storeRefreshToken(ctx, acc.Email, tr.RefreshToken); err != nil {
			return "", err
		}
	}
	m.accessToken = tr.AccessToken
	m.accessExp = time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second)
	return m.accessToken, nil
}

// GraphError ist eine Fehlerantwort von Microsoft Graph.
type GraphError struct {
	Status  int
	Code    string
	Message string
}

func (e *GraphError) Error() string {
	return fmt.Sprintf("Microsoft Graph %d %s: %s", e.Status, e.Code, e.Message)
}

// Graph führt einen Graph-Aufruf aus. pathAndQuery beginnt mit "/".
// Der Aufrufer muss resp.Body schließen. Fehlerstatus werden als *GraphError zurückgegeben.
func streamTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 60 * time.Second
	return t
}

func (m *Microsoft) Graph(ctx context.Context, method, pathAndQuery string, body io.Reader, headers map[string]string) (*http.Response, error) {
	return m.graphDo(ctx, m.http, method, pathAndQuery, body, headers)
}

// GraphStream ist wie Graph, aber ohne Gesamt-Timeout: für Downloads, die länger als eine Minute laufen.
func (m *Microsoft) GraphStream(ctx context.Context, pathAndQuery string) (*http.Response, error) {
	return m.graphDo(ctx, m.stream, http.MethodGet, pathAndQuery, nil, nil)
}

func (m *Microsoft) graphDo(ctx context.Context, client *http.Client, method, pathAndQuery string, body io.Reader, headers map[string]string) (*http.Response, error) {
	tok, err := m.token(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, graphBase+pathAndQuery, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Microsoft Graph nicht erreichbar: %w", err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		var e struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if json.Unmarshal(raw, &e) != nil || e.Error.Code == "" {
			e.Error.Message = firstLine(string(raw))
		}
		return nil, &GraphError{Status: resp.StatusCode, Code: e.Error.Code, Message: e.Error.Message}
	}
	return resp, nil
}

// GraphJSON sendet optional JSON und dekodiert die JSON-Antwort in out (falls out != nil).
func (m *Microsoft) GraphJSON(ctx context.Context, method, pathAndQuery string, in any, out any) error {
	var body io.Reader
	headers := map[string]string{}
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
		headers["Content-Type"] = "application/json"
	}
	resp, err := m.Graph(ctx, method, pathAndQuery, body, headers)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out)
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}
