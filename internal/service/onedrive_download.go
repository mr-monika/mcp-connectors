package service

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"path"
	"strings"
)

// Ausliefern von Dateien und Ordnern über Download-Links. Alles wird gestreamt:
// der Server hält höchstens kleine Puffer im Speicher, nie ganze Dateien.

const (
	maxZipFiles = 500
	maxZipBytes = 2 << 30 // 2 GB Originalgröße
	maxZipDepth = 10
)

// IsHEIC erkennt iPhone-Fotos.
func IsHEIC(name string) bool {
	ext := strings.ToLower(path.Ext(name))
	return ext == ".heic" || ext == ".heif"
}

func withExt(name, ext string) string {
	return strings.TrimSuffix(name, path.Ext(name)) + ext
}

// OpenFile öffnet eine Datei zum Streamen. Mit convertJPG werden HEIC-Fotos von OneDrive
// selbst nach JPG umgewandelt; der zurückgegebene Name hat dann die Endung .jpg.
// how beschreibt, wie die Datei geliefert wird (für Log und Selbsttest).
func (d *OneDrive) OpenFile(ctx context.Context, it DriveItem, convertJPG bool) (body io.ReadCloser, name, how string, err error) {
	if it.IsFolder {
		return nil, "", "", fmt.Errorf("%q ist ein Ordner", it.Name)
	}
	base := "/me/drive/items/" + url.PathEscape(it.ID)
	if convertJPG && IsHEIC(it.Name) {
		resp, err := d.ms.GraphStream(ctx, base+"/content?format=jpg&width=4032&height=4032")
		if err == nil {
			return resp.Body, withExt(it.Name, ".jpg"), "umgewandelt (format=jpg)", nil
		}
		slog.Warn("DRIVE HEIC-Umwandlung per format=jpg fehlgeschlagen, nehme Vorschaubild", "pfad", it.Label(), "fehler", err)
		resp, err2 := d.ms.GraphStream(ctx, base+"/thumbnails/0/c4032x4032/content")
		if err2 == nil {
			return resp.Body, withExt(it.Name, ".jpg"), "umgewandelt (Vorschaubild 4032px)", nil
		}
		return nil, "", "", fmt.Errorf("HEIC-Umwandlung fehlgeschlagen: %v; %v", err, err2)
	}
	resp, err := d.ms.GraphStream(ctx, base+"/content")
	if err != nil {
		return nil, "", "", err
	}
	return resp.Body, it.Name, "original", nil
}

type zipEntry struct {
	item DriveItem
	rel  string
}

// folderFiles sammelt alle Dateien unterhalb eines Ordners (rekursiv, mit Grenzen).
func (d *OneDrive) folderFiles(ctx context.Context, folder DriveItem) ([]zipEntry, error) {
	type dir struct {
		id, rel string
		depth   int
	}
	queue := []dir{{id: folder.ID}}
	var out []zipEntry
	var total int64
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		items, err := d.ListFolder(ctx, cur.id)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			rel := it.Name
			if cur.rel != "" {
				rel = cur.rel + "/" + it.Name
			}
			if it.IsFolder {
				if cur.depth+1 >= maxZipDepth {
					return nil, fmt.Errorf("Ordner ist zu tief verschachtelt (mehr als %d Ebenen)", maxZipDepth)
				}
				queue = append(queue, dir{id: it.ID, rel: rel, depth: cur.depth + 1})
				continue
			}
			out = append(out, zipEntry{item: it, rel: rel})
			total += it.Size
			if len(out) > maxZipFiles {
				return nil, fmt.Errorf("Ordner enthält mehr als %d Dateien, bitte einen Unterordner wählen", maxZipFiles)
			}
			if total > maxZipBytes {
				return nil, fmt.Errorf("Ordner ist größer als %s, bitte einen Unterordner wählen", humanSize(maxZipBytes))
			}
		}
	}
	return out, nil
}

// FolderSummary zählt Dateien und Größe, damit das Werkzeug vorab Bescheid geben kann.
func (d *OneDrive) FolderSummary(ctx context.Context, folder DriveItem) (files int, size int64, heic int, err error) {
	entries, err := d.folderFiles(ctx, folder)
	if err != nil {
		return 0, 0, 0, err
	}
	for _, e := range entries {
		size += e.item.Size
		if IsHEIC(e.item.Name) {
			heic++
		}
	}
	return len(entries), size, heic, nil
}

// WriteZip schreibt einen Ordner als ZIP (ohne Kompression, Fotos und PDFs sind ohnehin komprimiert).
// Scheitert eine einzelne Datei, geht es weiter; die Fehler stehen in _FEHLER.txt im ZIP.
func (d *OneDrive) WriteZip(ctx context.Context, w io.Writer, folder DriveItem, convertJPG bool) (files int, err error) {
	entries, err := d.folderFiles(ctx, folder)
	if err != nil {
		return 0, err
	}
	zw := zip.NewWriter(w)
	var failed []string
	used := map[string]bool{}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return files, err
		}
		body, name, _, err := d.OpenFile(ctx, e.item, convertJPG)
		if err != nil {
			failed = append(failed, e.rel+": "+err.Error())
			continue
		}
		rel := path.Join(path.Dir(e.rel), name)
		if used[rel] { // z. B. Foto.heic und Foto.jpg im selben Ordner
			rel = withExt(rel, "") + " (aus HEIC)" + path.Ext(rel)
		}
		used[rel] = true
		fw, err := zw.CreateHeader(&zip.FileHeader{Name: rel, Method: zip.Store, Modified: e.item.Modified})
		if err != nil {
			body.Close()
			return files, err
		}
		_, err = io.Copy(fw, body)
		body.Close()
		if err != nil {
			// Ab hier ist das ZIP kaputt (Verbindung weg oder Quelle abgebrochen).
			return files, fmt.Errorf("%s: %w", e.rel, err)
		}
		files++
	}
	if len(failed) > 0 {
		fw, err := zw.Create("_FEHLER.txt")
		if err == nil {
			_, _ = io.WriteString(fw, "Diese Dateien konnten nicht geladen werden:\n"+strings.Join(failed, "\n")+"\n")
		}
	}
	if err := zw.Close(); err != nil {
		return files, err
	}
	if files == 0 && len(entries) > 0 {
		return 0, errors.New("keine Datei konnte geladen werden")
	}
	return files, nil
}
