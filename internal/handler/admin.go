package handler

import (
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mr-monika/mcp-connectors/internal/repo"
	"github.com/mr-monika/mcp-connectors/internal/service"
)

// AdminHandler: Statusseite, Microsoft verbinden, alle Claude-Sitzungen abmelden.
type AdminHandler struct {
	login  *service.Login
	signer *service.Signer
	oauth  *service.OAuth
	ms     *service.Microsoft
	mail   *service.MailService
	pages  *Pages
	secure bool
}

const (
	adminCookie   = "admin_session"
	msStateCookie = "ms_oauth"
	adminTTL      = 30 * time.Minute
)

func NewAdminHandler(login *service.Login, signer *service.Signer, oauth *service.OAuth, ms *service.Microsoft,
	mail *service.MailService, pages *Pages, secure bool) *AdminHandler {
	return &AdminHandler{login: login, signer: signer, oauth: oauth, ms: ms, mail: mail, pages: pages, secure: secure}
}

func (h *AdminHandler) setCookie(w http.ResponseWriter, name, value string, ttl time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: int(ttl.Seconds()),
		HttpOnly: true, Secure: h.secure, SameSite: http.SameSiteLaxMode,
	})
}

func (h *AdminHandler) clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: h.secure})
}

func (h *AdminHandler) loggedIn(r *http.Request) bool {
	c, err := r.Cookie(adminCookie)
	if err != nil {
		return false
	}
	v, ok := h.signer.Verify(c.Value)
	if !ok || !strings.HasPrefix(v, "admin.") {
		return false
	}
	exp, err := strconv.ParseInt(strings.TrimPrefix(v, "admin."), 10, 64)
	return err == nil && time.Now().Unix() < exp
}

// RequireAdmin schützt die Admin-Seiten.
func (h *AdminHandler) RequireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.loggedIn(r) {
			http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *AdminHandler) LoginForm(w http.ResponseWriter, r *http.Request) {
	h.pages.Render(w, http.StatusOK, "login.html", loginPage{Title: "Verwaltung", Action: "/admin/login"})
}

func (h *AdminHandler) LoginSubmit(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		h.pages.Error(w, http.StatusBadRequest, "Ungültiges Formular")
		return
	}
	if msg := h.login.Check(ClientIP(r), r.PostForm.Get("password"), r.PostForm.Get("code")); msg != "" {
		h.pages.Render(w, http.StatusUnauthorized, "login.html", loginPage{Title: "Verwaltung", Action: "/admin/login", Error: msg})
		return
	}
	exp := time.Now().Add(adminTTL).Unix()
	h.setCookie(w, adminCookie, h.signer.Sign("admin."+strconv.FormatInt(exp, 10)), adminTTL)
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (h *AdminHandler) Logout(w http.ResponseWriter, r *http.Request) {
	h.clearCookie(w, adminCookie)
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}

type adminPage struct {
	Flash        string
	Error        string
	MSConfigured bool
	MSAccount    string
	Mailboxes    []string
	SentToday    int64
	DailyLimit   int64
	Sessions     int64
	RecentSends  []repo.ListRecentSendsRow
}

func (h *AdminHandler) Dashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	page := adminPage{
		Flash:        r.URL.Query().Get("ok"),
		Error:        r.URL.Query().Get("err"),
		MSConfigured: h.ms.Configured(),
		Mailboxes:    h.mail.Addresses(),
		DailyLimit:   h.mail.DailyLimit(),
	}
	var err error
	if page.MSConfigured {
		if page.MSAccount, err = h.ms.Status(ctx); err != nil {
			slog.Error("Microsoft-Status", "err", err)
		}
	}
	if page.SentToday, err = h.mail.SentToday(ctx); err != nil {
		slog.Error("Versandzähler", "err", err)
	}
	if page.Sessions, err = h.oauth.ActiveSessions(ctx); err != nil {
		slog.Error("Sitzungszähler", "err", err)
	}
	if page.RecentSends, err = h.mail.RecentSends(ctx, 20); err != nil {
		slog.Error("Versandprotokoll", "err", err)
	}
	h.pages.Render(w, http.StatusOK, "admin.html", page)
}

func (h *AdminHandler) MSConnect(w http.ResponseWriter, r *http.Request) {
	if !h.ms.Configured() {
		http.Redirect(w, r, "/admin?err="+urlq("MS_CLIENT_ID/MS_CLIENT_SECRET fehlen in der .env"), http.StatusSeeOther)
		return
	}
	state, err1 := service.RandomToken(24)
	verifier, err2 := service.RandomToken(48)
	if err1 != nil || err2 != nil {
		h.pages.Error(w, http.StatusInternalServerError, "Interner Fehler")
		return
	}
	h.setCookie(w, msStateCookie, h.signer.Sign(state+"."+verifier), 10*time.Minute)
	http.Redirect(w, r, h.ms.AuthURL(state, service.PKCEChallengeS256(verifier)), http.StatusSeeOther)
}

func (h *AdminHandler) MSCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		http.Redirect(w, r, "/admin?err="+urlq("Microsoft: "+e+" "+q.Get("error_description")), http.StatusSeeOther)
		return
	}
	c, err := r.Cookie(msStateCookie)
	if err != nil {
		h.pages.Error(w, http.StatusBadRequest, "Anmeldung abgelaufen, bitte erneut starten.")
		return
	}
	h.clearCookie(w, msStateCookie)
	v, ok := h.signer.Verify(c.Value)
	state, verifier, found := strings.Cut(v, ".")
	if !ok || !found || !service.ConstantTimeEqual(state, q.Get("state")) {
		h.pages.Error(w, http.StatusBadRequest, "Ungültige Anmeldung (state stimmt nicht).")
		return
	}
	email, err := h.ms.Connect(r.Context(), q.Get("code"), verifier)
	if err != nil {
		slog.Error("Microsoft verbinden", "err", err)
		http.Redirect(w, r, "/admin?err="+urlq(err.Error()), http.StatusSeeOther)
		return
	}
	slog.Info("MS_CONNECTED", "account", email)
	http.Redirect(w, r, "/admin?ok="+urlq("Microsoft-Konto verbunden: "+email), http.StatusSeeOther)
}

func (h *AdminHandler) MSDisconnect(w http.ResponseWriter, r *http.Request) {
	if err := h.ms.Disconnect(r.Context()); err != nil {
		slog.Error("Microsoft trennen", "err", err)
		http.Redirect(w, r, "/admin?err="+urlq("Trennen fehlgeschlagen"), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin?ok="+urlq("Microsoft-Verbindung entfernt. Zusätzlich in account.microsoft.com unter Datenschutz → Apps und Dienste den Zugriff widerrufen."), http.StatusSeeOther)
}

func (h *AdminHandler) RevokeAll(w http.ResponseWriter, r *http.Request) {
	n, err := h.oauth.RevokeAll(r.Context())
	if err != nil {
		slog.Error("Tokens widerrufen", "err", err)
		http.Redirect(w, r, "/admin?err="+urlq("Widerrufen fehlgeschlagen"), http.StatusSeeOther)
		return
	}
	slog.Info("TOKENS_REVOKED", "count", n)
	http.Redirect(w, r, "/admin?ok="+urlq("Alle Claude-Sitzungen abgemeldet. claude.ai muss sich neu verbinden."), http.StatusSeeOther)
}

func urlq(s string) string { return url.QueryEscape(s) }
