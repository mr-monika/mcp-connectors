package handler

import (
	"encoding/json"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// ClientIP: Der Container ist nur über Caddy erreichbar (Port an 127.0.0.1 gebunden).
// Caddy überschreibt X-Forwarded-For von nicht vertrauenswürdigen Clients, deshalb ist der
// letzte Eintrag die echte Client-IP. X-Real-IP & Co. werden bewusst ignoriert.
func ClientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		if ip := strings.TrimSpace(parts[len(parts)-1]); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// SecurityHeaders setzt restriktive Header für alle Antworten.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		// form-action muss die Ziele der Weiterleitungen nach Formularen erlauben (Chrome prüft das).
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self' data:; "+
			"form-action 'self' https://claude.ai https://claude.com https://login.microsoftonline.com https://login.live.com; "+
			"frame-ancestors 'none'; base-uri 'none'")
		h.Set("Strict-Transport-Security", "max-age=31536000")
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// RequestLog protokolliert ohne Query-String, damit keine Codes/Tokens im Log landen.
func RequestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		slog.Info("http", "method", r.Method, "path", r.URL.Path, "status", rec.status,
			"ms", time.Since(start).Milliseconds(), "ip", ClientIP(r))
	})
}

// IPAllowlist lässt nur Anfragen aus den angegebenen Netzen durch. Leere Liste = alle erlaubt.
func IPAllowlist(prefixes []netip.Prefix) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if len(prefixes) == 0 {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip, err := netip.ParseAddr(ClientIP(r))
			if err == nil {
				ip = ip.Unmap()
				for _, p := range prefixes {
					if p.Contains(ip) {
						next.ServeHTTP(w, r)
						return
					}
				}
			}
			slog.Warn("IP_BLOCKED", "ip", ClientIP(r), "path", r.URL.Path)
			http.Error(w, "forbidden", http.StatusForbidden)
		})
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("JSON schreiben", "err", err)
	}
}

// Pages rendert die HTML-Seiten.
type Pages struct {
	tmpl *template.Template
}

func NewPages(dir string) (*Pages, error) {
	t, err := template.ParseGlob(dir + "/*.html")
	if err != nil {
		return nil, err
	}
	return &Pages{tmpl: t}, nil
}

func (p *Pages) Render(w http.ResponseWriter, status int, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := p.tmpl.ExecuteTemplate(w, name, data); err != nil {
		slog.Error("Template rendern", "template", name, "err", err)
	}
}

func (p *Pages) Error(w http.ResponseWriter, status int, msg string) {
	p.Render(w, status, "error.html", map[string]any{"Message": msg})
}
