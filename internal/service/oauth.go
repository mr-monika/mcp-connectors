package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mr-monika/mcp-connectors/internal/repo"
)

// OAuth ist ein minimaler OAuth-2.1-Autorisierungsserver für genau einen Client (claude.ai)
// und genau einen Nutzer.
//
//   - keine dynamische Client-Registrierung: Client-ID + Secret stehen in der .env
//   - nur Authorization Code + PKCE (S256) und Refresh Token
//   - Tokens sind an eine Zielgruppe gebunden ("mail" oder "data")
//   - Refresh-Tokens sind einmalig gültig und werden bei jeder Nutzung erneuert
type OAuth struct {
	q            *repo.Queries
	clientID     string
	clientSecret string
	redirectURIs []string
	audiences    map[string]string // Resource-URL -> Zielgruppe

	mu      sync.Mutex
	pending map[string]*AuthRequest // Login-Formular offen
	codes   map[string]*issuedCode  // ausgegebene, noch nicht eingelöste Codes
}

// AuthRequest ist eine geprüfte /authorize-Anfrage, die auf den Login wartet.
type AuthRequest struct {
	RedirectURI   string
	State         string
	CodeChallenge string
	Audience      string
	Expires       time.Time
}

type issuedCode struct {
	req     AuthRequest
	expires time.Time
}

const (
	AccessTokenTTL  = time.Hour
	RefreshTokenTTL = 30 * 24 * time.Hour
	authCodeTTL     = 2 * time.Minute
	pendingTTL      = 10 * time.Minute

	// AudienceAll wird nur vergeben, wenn der Client keinen "resource"-Parameter schickt.
	AudienceAll = "*"
)

var (
	ErrInvalidClient = errors.New("invalid_client")
	ErrInvalidGrant  = errors.New("invalid_grant")
)

func NewOAuth(q *repo.Queries, clientID, clientSecret string, redirectURIs []string, audiences map[string]string) *OAuth {
	return &OAuth{
		q:            q,
		clientID:     clientID,
		clientSecret: clientSecret,
		redirectURIs: redirectURIs,
		audiences:    audiences,
		pending:      make(map[string]*AuthRequest),
		codes:        make(map[string]*issuedCode),
	}
}

// ValidateRedirect prüft Client-ID und Redirect-URI. Nur wenn beides stimmt, darf
// überhaupt zur Redirect-URI zurückgeleitet werden (auch mit Fehlermeldungen).
func (o *OAuth) ValidateRedirect(clientID, redirectURI string) error {
	if !ConstantTimeEqual(clientID, o.clientID) {
		return fmt.Errorf("unbekannte client_id")
	}
	if !slices.Contains(o.redirectURIs, redirectURI) {
		return fmt.Errorf("redirect_uri ist nicht freigegeben")
	}
	return nil
}

// AudienceFor bildet den "resource"-Parameter auf eine Zielgruppe ab.
func (o *OAuth) AudienceFor(resource string) (string, error) {
	if resource == "" {
		return AudienceAll, nil
	}
	aud, ok := o.audiences[resource]
	if !ok {
		return "", fmt.Errorf("unbekannte resource %q", resource)
	}
	return aud, nil
}

// StartPending legt eine wartende Anfrage an und gibt deren ID für das Login-Formular zurück.
func (o *OAuth) StartPending(req AuthRequest) (string, error) {
	id, err := RandomToken(24)
	if err != nil {
		return "", err
	}
	req.Expires = time.Now().Add(pendingTTL)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.cleanupLocked()
	o.pending[id] = &req
	return id, nil
}

func (o *OAuth) GetPending(id string) (*AuthRequest, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	req, ok := o.pending[id]
	if !ok || time.Now().After(req.Expires) {
		return nil, false
	}
	return req, true
}

// CompletePending wird nach erfolgreichem Login aufgerufen und erzeugt den Autorisierungscode.
func (o *OAuth) CompletePending(id string) (*AuthRequest, string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	req, ok := o.pending[id]
	if !ok || time.Now().After(req.Expires) {
		return nil, "", fmt.Errorf("Anmeldeanfrage abgelaufen, bitte in claude.ai neu verbinden")
	}
	delete(o.pending, id)
	code, err := RandomToken(32)
	if err != nil {
		return nil, "", err
	}
	o.codes[string(HashToken(code))] = &issuedCode{req: *req, expires: time.Now().Add(authCodeTTL)}
	return req, code, nil
}

func (o *OAuth) cleanupLocked() {
	now := time.Now()
	for id, req := range o.pending {
		if now.After(req.Expires) {
			delete(o.pending, id)
		}
	}
	for h, c := range o.codes {
		if now.After(c.expires) {
			delete(o.codes, h)
		}
	}
}

// ClientID gibt die erwartete Client-ID zurück (nur für Diagnose-Logs).
func (o *OAuth) ClientID() string { return o.clientID }

// CheckClient prüft die Client-Zugangsdaten am Token-Endpunkt.
func (o *OAuth) CheckClient(clientID, clientSecret string) error {
	if !ConstantTimeEqual(clientID, o.clientID) || !ConstantTimeEqual(clientSecret, o.clientSecret) {
		return ErrInvalidClient
	}
	return nil
}

type TokenPair struct {
	AccessToken  string
	RefreshToken string
	ExpiresIn    int64
}

// ExchangeCode löst einen Autorisierungscode ein (einmalig).
func (o *OAuth) ExchangeCode(ctx context.Context, code, redirectURI, verifier, resource string) (*TokenPair, error) {
	o.mu.Lock()
	key := string(HashToken(code))
	issued, ok := o.codes[key]
	delete(o.codes, key)
	o.mu.Unlock()

	if !ok || time.Now().After(issued.expires) {
		return nil, ErrInvalidGrant
	}
	if issued.req.RedirectURI != redirectURI {
		return nil, ErrInvalidGrant
	}
	if verifier == "" || !ConstantTimeEqual(PKCEChallengeS256(verifier), issued.req.CodeChallenge) {
		return nil, ErrInvalidGrant
	}
	if resource != "" {
		aud, err := o.AudienceFor(resource)
		if err != nil || aud != issued.req.Audience {
			return nil, ErrInvalidGrant
		}
	}
	return o.issue(ctx, issued.req.Audience)
}

// Refresh löst einen Refresh-Token ein und gibt ein neues Paar aus.
func (o *OAuth) Refresh(ctx context.Context, refreshToken, resource string) (*TokenPair, error) {
	aud, err := o.q.ConsumeRefreshToken(ctx, HashToken(refreshToken))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrInvalidGrant
	}
	if err != nil {
		return nil, err
	}
	if resource != "" {
		want, err := o.AudienceFor(resource)
		if err != nil || (aud != AudienceAll && want != aud) {
			return nil, ErrInvalidGrant
		}
	}
	return o.issue(ctx, aud)
}

func (o *OAuth) issue(ctx context.Context, audience string) (*TokenPair, error) {
	access, err := RandomToken(32)
	if err != nil {
		return nil, err
	}
	refresh, err := RandomToken(32)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if err := o.q.InsertToken(ctx, repo.InsertTokenParams{
		TokenHash: HashToken(access),
		Kind:      "access",
		Audience:  audience,
		ExpiresAt: pgtype.Timestamptz{Time: now.Add(AccessTokenTTL), Valid: true},
	}); err != nil {
		return nil, err
	}
	if err := o.q.InsertToken(ctx, repo.InsertTokenParams{
		TokenHash: HashToken(refresh),
		Kind:      "refresh",
		Audience:  audience,
		ExpiresAt: pgtype.Timestamptz{Time: now.Add(RefreshTokenTTL), Valid: true},
	}); err != nil {
		return nil, err
	}
	if audience == AudienceAll {
		slog.Warn("Token ohne resource-Parameter ausgestellt; gilt für alle Connectors")
	}
	return &TokenPair{AccessToken: access, RefreshToken: refresh, ExpiresIn: int64(AccessTokenTTL.Seconds())}, nil
}

// VerifyAccess prüft einen Bearer-Token für eine Zielgruppe.
func (o *OAuth) VerifyAccess(ctx context.Context, token, audience string) (time.Time, error) {
	row, err := o.q.GetAccessToken(ctx, HashToken(token))
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, ErrInvalidGrant
	}
	if err != nil {
		return time.Time{}, err
	}
	if row.Audience != audience && row.Audience != AudienceAll {
		return time.Time{}, ErrInvalidGrant
	}
	return row.ExpiresAt.Time, nil
}

// RevokeAll meldet claude.ai überall ab.
func (o *OAuth) RevokeAll(ctx context.Context) (int64, error) {
	return o.q.DeleteAllTokens(ctx)
}

func (o *OAuth) ActiveSessions(ctx context.Context) (int64, error) {
	return o.q.CountActiveRefreshTokens(ctx)
}

// CleanupLoop löscht abgelaufene Tokens einmal pro Stunde.
func (o *OAuth) CleanupLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := o.q.DeleteExpiredTokens(ctx)
			if err != nil {
				slog.Error("abgelaufene Tokens löschen", "err", err)
				continue
			}
			if n > 0 {
				slog.Info("abgelaufene Tokens gelöscht", "anzahl", n)
			}
			o.mu.Lock()
			o.cleanupLocked()
			o.mu.Unlock()
		}
	}
}
