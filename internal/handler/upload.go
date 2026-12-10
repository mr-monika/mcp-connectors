package handler

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/mr-monika/mcp-connectors/internal/service"
)

// Upload nimmt eine Datei über einen Einmal-Link entgegen (PUT/POST /upload/{token}).
// Rohdaten im Body (curl --data-binary @datei) oder multipart/form-data mit einem Feld "file".
// Kein IP-Filter: die Arbeitsumgebung von Claude hat andere Adressen; geschützt durch den Token.
func Upload(links *service.UploadLinks, drive *service.OneDrive) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		target, ok := links.Take(chi.URLParam(r, "token"))
		if !ok {
			slog.Warn("UPLOAD abgelehnt: Link ungültig, abgelaufen oder schon benutzt", "ip", ClientIP(r))
			http.Error(w, "Upload-Link ungültig, abgelaufen oder schon benutzt. Bitte neuen Link erzeugen.", http.StatusNotFound)
			return
		}

		limit := service.MaxUploadBytes()
		r.Body = http.MaxBytesReader(w, r.Body, limit+1<<20) // Spielraum für multipart-Kopf
		data, err := readUploadBody(r, limit)
		if err != nil {
			slog.Warn("UPLOAD fehlgeschlagen", "pfad", target.Path, "fehler", err)
			http.Error(w, "Upload fehlgeschlagen: "+err.Error()+". Bitte neuen Link erzeugen.", http.StatusBadRequest)
			return
		}
		if len(data) == 0 {
			http.Error(w, "Leere Datei. Bitte neuen Link erzeugen.", http.StatusBadRequest)
			return
		}

		it, replaced, err := drive.Save(r.Context(), target.Path, data, target.Overwrite)
		if err != nil {
			slog.Warn("UPLOAD fehlgeschlagen", "pfad", target.Path, "fehler", err)
			http.Error(w, "Speichern in OneDrive fehlgeschlagen: "+err.Error(), http.StatusBadGateway)
			return
		}
		verb := "Gespeichert"
		if replaced {
			verb = "Ersetzt (vorherige Fassung im Versionsverlauf)"
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintf(w, "%s: %s (%d Bytes)\n", verb, it.Path, len(data))
	}
}

func readUploadBody(r *http.Request, limit int64) ([]byte, error) {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	var src io.Reader = r.Body
	if strings.HasPrefix(mediaType, "multipart/") {
		mr, err := r.MultipartReader()
		if err != nil {
			return nil, err
		}
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				return nil, errors.New("kein Dateifeld im Formular")
			}
			if err != nil {
				return nil, err
			}
			if part.FileName() != "" || part.FormName() == "file" {
				src = part
				break
			}
		}
	}
	data, err := io.ReadAll(io.LimitReader(src, limit+1))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, fmt.Errorf("Datei zu groß (Grenze %d MB)", limit>>20)
		}
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("Datei zu groß (Grenze %d MB)", limit>>20)
	}
	return data, nil
}
