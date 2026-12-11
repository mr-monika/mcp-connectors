package handler

import (
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mr-monika/mcp-connectors/internal/service"
)

// Download liefert eine Datei oder einen Ordner (als ZIP) über einen Einmal-Link aus (GET /download/{token}).
// Kein IP-Filter: die Arbeitsumgebung von Claude hat andere Adressen; geschützt durch den Token.
func Download(links *service.DownloadLinks, drive *service.OneDrive) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		target, ok := links.Take(chi.URLParam(r, "token"))
		if !ok {
			slog.Warn("DOWNLOAD abgelehnt: Link ungültig, abgelaufen oder schon benutzt", "ip", ClientIP(r))
			http.Error(w, "Download-Link ungültig, abgelaufen oder schon benutzt. Bitte neuen Link erzeugen.", http.StatusNotFound)
			return
		}
		// Große Ordner brauchen länger als das allgemeine Schreib-Timeout des Servers.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(30 * time.Minute))
		it := target.Item
		start := time.Now()

		if it.IsFolder {
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Disposition", attachment(it.Name+".zip"))
			n, err := drive.WriteZip(r.Context(), w, it, target.ConvertJPG)
			if err != nil {
				// Header sind evtl. schon gesendet; Abbruch erkennt curl am unvollständigen ZIP.
				slog.Warn("DOWNLOAD Ordner fehlgeschlagen", "pfad", it.Label(), "dateien", n, "fehler", err)
				if n == 0 {
					http.Error(w, "Ordner konnte nicht geladen werden: "+err.Error(), http.StatusBadGateway)
				}
				return
			}
			slog.Info("DOWNLOAD Ordner als ZIP", "pfad", it.Label(), "dateien", n, "ms", time.Since(start).Milliseconds())
			return
		}

		body, name, how, err := drive.OpenFile(r.Context(), it, target.ConvertJPG)
		if err != nil {
			slog.Warn("DOWNLOAD fehlgeschlagen", "pfad", it.Label(), "fehler", err)
			http.Error(w, "Datei konnte nicht geladen werden: "+err.Error(), http.StatusBadGateway)
			return
		}
		defer body.Close()
		ct := mime.TypeByExtension(strings.ToLower(path.Ext(name)))
		if ct == "" {
			ct = "application/octet-stream"
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Content-Disposition", attachment(name))
		w.Header().Set("X-Content-Type-Options", "nosniff")
		n, err := io.Copy(w, body)
		if err != nil {
			slog.Warn("DOWNLOAD abgebrochen", "pfad", it.Label(), "bytes", n, "fehler", err)
			return
		}
		slog.Info("DOWNLOAD Datei", "pfad", it.Label(), "art", how, "bytes", n, "ms", time.Since(start).Milliseconds())
	}
}

func attachment(name string) string {
	if v := mime.FormatMediaType("attachment", map[string]string{"filename": name}); v != "" {
		return v
	}
	return "attachment"
}
