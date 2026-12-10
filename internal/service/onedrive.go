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
)

// OneDrive greift über Microsoft Graph auf das private OneDrive zu. Es wird nichts lokal
// gespeichert; Dateien werden nur beim Lesen geladen.
//
// Claude darf im gesamten OneDrive lesen, speichern, überschreiben, Ordner anlegen,
// umbenennen, verschieben und löschen. Löschen landet immer im OneDrive-Papierkorb
// (endgültiges Löschen gibt es bewusst nicht) und ist pro Tag begrenzt.
// Jede Änderung wird mit Pfad im Server-Log festgehalten ("DRIVE ...").
type OneDrive struct {
	ms            *Microsoft
	defaultFolder string // Ziel für save_file, wenn nur ein Dateiname angegeben ist
	deleteLimit   int
	loc           *time.Location

	mu         sync.Mutex
	deleteDay  string
	deleteUsed int
}

const (
	simpleUploadBytes = 4 << 20        // bis hier reicht ein einfacher PUT
	maxUploadBytes    = 25 << 20       // darüber wird abgelehnt
	uploadChunkBytes  = 32 * 320 << 10 // 10 MiB, muss ein Vielfaches von 320 KiB sein
)

func NewOneDrive(ms *Microsoft, defaultFolder string, deleteLimit int, loc *time.Location) *OneDrive {
	if loc == nil {
		loc = time.UTC
	}
	return &OneDrive{
		ms:            ms,
		defaultFolder: strings.Trim(defaultFolder, "/"),
		deleteLimit:   deleteLimit,
		loc:           loc,
	}
}

func (d *OneDrive) DefaultFolder() string { return d.defaultFolder }
func (d *OneDrive) DeleteLimit() int      { return d.deleteLimit }

type DriveItem struct {
	ID       string
	Name     string
	Path     string // vollständiger Pfad, wenn bekannt
	IsFolder bool
	IsRoot   bool
	Size     int64
	Modified time.Time
	MIME     string
}

type graphDriveItem struct {
	ID                   string    `json:"id"`
	Name                 string    `json:"name"`
	Size                 int64     `json:"size"`
	LastModifiedDateTime time.Time `json:"lastModifiedDateTime"`
	Folder               *struct {
		ChildCount int64 `json:"childCount"`
	} `json:"folder"`
	File *struct {
		MimeType string `json:"mimeType"`
	} `json:"file"`
	Root            *struct{} `json:"root"`
	ParentReference *struct {
		Path string `json:"path"`
	} `json:"parentReference"`
}

func (g *graphDriveItem) toItem() DriveItem {
	it := DriveItem{
		ID:       g.ID,
		Name:     g.Name,
		IsFolder: g.Folder != nil,
		IsRoot:   g.Root != nil,
		Size:     g.Size,
		Modified: g.LastModifiedDateTime,
	}
	if g.File != nil {
		it.MIME = g.File.MimeType
	}
	if it.IsRoot {
		it.Path = "/"
		return it
	}
	if g.ParentReference != nil && g.ParentReference.Path != "" {
		parent := g.ParentReference.Path
		if i := strings.Index(parent, "root:"); i >= 0 {
			parent = parent[i+len("root:"):]
		}
		parent, _ = url.PathUnescape(parent)
		it.Path = strings.TrimSuffix(parent, "/") + "/" + g.Name
	}
	return it
}

func (it *DriveItem) Label() string {
	if it.Path != "" {
		return it.Path
	}
	return it.Name + " (id " + it.ID + ")"
}

const driveSelect = "id,name,size,lastModifiedDateTime,folder,file,root,parentReference"

// cleanPath normalisiert einen Pfad ("Dokumente//a/" -> "Dokumente/a") und lehnt ".." ab.
func cleanPath(p string) (string, error) {
	p = strings.Trim(strings.TrimSpace(p), "/")
	if p == "" {
		return "", nil
	}
	var parts []string
	for _, part := range strings.Split(p, "/") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if part == "." || part == ".." {
			return "", fmt.Errorf("ungültiger Pfad %q", p)
		}
		if strings.ContainsAny(part, `\:*?"<>|`) {
			return "", fmt.Errorf("ungültiges Zeichen in %q (nicht erlaubt: \\ : * ? \" < > |)", part)
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "/"), nil
}

// escapePath kodiert jeden Pfadteil einzeln.
func escapePath(p string) (string, error) {
	clean, err := cleanPath(p)
	if err != nil || clean == "" {
		return "", err
	}
	parts := strings.Split(clean, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/"), nil
}

// itemBase liefert den Graph-Pfad für ein Element: Pfade beginnen mit "/", sonst ist es eine ID.
func itemBase(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" || ref == "/" {
		return "/me/drive/root", nil
	}
	if strings.HasPrefix(ref, "/") {
		esc, err := escapePath(ref)
		if err != nil {
			return "", err
		}
		if esc == "" {
			return "/me/drive/root", nil
		}
		return "/me/drive/root:/" + esc + ":", nil
	}
	return "/me/drive/items/" + url.PathEscape(ref), nil
}

func (d *OneDrive) ListFolder(ctx context.Context, ref string) ([]DriveItem, error) {
	base, err := itemBase(ref)
	if err != nil {
		return nil, err
	}
	next := base + "/children?$top=200&$select=" + driveSelect + "&$orderby=name"
	var out []DriveItem
	for next != "" && len(out) < 1000 {
		var resp struct {
			Value    []graphDriveItem `json:"value"`
			NextLink string           `json:"@odata.nextLink"`
		}
		if err := d.ms.GraphJSON(ctx, http.MethodGet, next, nil, &resp); err != nil {
			return nil, notFoundHint(err, ref)
		}
		for i := range resp.Value {
			out = append(out, resp.Value[i].toItem())
		}
		next = strings.TrimPrefix(resp.NextLink, graphBase)
	}
	return out, nil
}

func (d *OneDrive) Search(ctx context.Context, query string, limit int) ([]DriveItem, error) {
	q := strings.ReplaceAll(strings.TrimSpace(query), "'", "''")
	if q == "" {
		return nil, errors.New("Suchbegriff fehlt")
	}
	path := fmt.Sprintf("/me/drive/root/search(q='%s')?$top=%d&$select=%s", url.PathEscape(q), limit, driveSelect)
	var resp struct {
		Value []graphDriveItem `json:"value"`
	}
	if err := d.ms.GraphJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	out := make([]DriveItem, 0, len(resp.Value))
	for i := range resp.Value {
		out = append(out, resp.Value[i].toItem())
	}
	return out, nil
}

func (d *OneDrive) Item(ctx context.Context, ref string) (*DriveItem, error) {
	base, err := itemBase(ref)
	if err != nil {
		return nil, err
	}
	var g graphDriveItem
	if err := d.ms.GraphJSON(ctx, http.MethodGet, base+"?$select="+driveSelect, nil, &g); err != nil {
		return nil, notFoundHint(err, ref)
	}
	it := g.toItem()
	return &it, nil
}

// Download lädt eine Datei (bis maxDownloadBytes) in den Speicher.
func (d *OneDrive) Download(ctx context.Context, ref string) (*DriveItem, []byte, error) {
	it, err := d.Item(ctx, ref)
	if err != nil {
		return nil, nil, err
	}
	if it.IsFolder {
		return nil, nil, fmt.Errorf("%q ist ein Ordner, keine Datei", it.Name)
	}
	if it.Size > maxDownloadBytes {
		return nil, nil, fmt.Errorf("Datei ist zu groß (%s, Grenze %s)", humanSize(it.Size), humanSize(maxDownloadBytes))
	}
	// Graph leitet auf eine vorab signierte Download-URL um; Go entfernt dabei den
	// Authorization-Header automatisch (anderer Host).
	resp, err := d.ms.Graph(ctx, http.MethodGet, "/me/drive/items/"+url.PathEscape(it.ID)+"/content", nil, nil)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDownloadBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("Download: %w", err)
	}
	if int64(len(data)) > maxDownloadBytes {
		return nil, nil, errors.New("Datei ist zu groß")
	}
	return it, data, nil
}

// Save speichert eine Datei unter einem vollständigen Pfad. Nur ein Dateiname landet im
// Standardordner. Fehlende Ordner legt OneDrive automatisch an. Mit overwrite=false schlägt
// das Speichern fehl, wenn die Datei existiert; mit overwrite=true wird sie ersetzt
// (OneDrive behält die vorherige Fassung im Versionsverlauf).
func (d *OneDrive) Save(ctx context.Context, path string, data []byte, overwrite bool) (*DriveItem, bool, error) {
	clean, err := cleanPath(path)
	if err != nil {
		return nil, false, err
	}
	if clean == "" {
		return nil, false, errors.New("Pfad bzw. Dateiname fehlt")
	}
	if !strings.Contains(clean, "/") && d.defaultFolder != "" {
		clean = d.defaultFolder + "/" + clean
	}
	if len(data) > maxUploadBytes {
		return nil, false, fmt.Errorf("Datei ist zu groß zum Hochladen (%s, Grenze %s)", humanSize(int64(len(data))), humanSize(maxUploadBytes))
	}

	existed := false
	if existing, err := d.Item(ctx, "/"+clean); err == nil {
		if existing.IsFolder {
			return nil, false, fmt.Errorf("unter /%s liegt ein Ordner, keine Datei", clean)
		}
		existed = true
		if !overwrite {
			return nil, false, fmt.Errorf("/%s existiert bereits. Zum Ersetzen overwrite=true setzen oder einen anderen Namen wählen", clean)
		}
	}

	esc, err := escapePath(clean)
	if err != nil {
		return nil, false, err
	}
	behavior := "fail"
	if overwrite {
		behavior = "replace"
	}
	var g *graphDriveItem
	if len(data) <= simpleUploadBytes {
		g, err = d.simpleUpload(ctx, esc, behavior, data)
	} else {
		g, err = d.sessionUpload(ctx, esc, behavior, data)
	}
	if err != nil {
		var ge *GraphError
		if errors.As(err, &ge) && ge.Status == http.StatusConflict {
			return nil, false, fmt.Errorf("/%s existiert bereits. Zum Ersetzen overwrite=true setzen", clean)
		}
		return nil, false, err
	}
	it := g.toItem()
	if it.Path == "" {
		it.Path = "/" + clean
	}
	if existed {
		slog.Info("DRIVE überschrieben", "pfad", it.Path, "groesse", len(data))
	} else {
		slog.Info("DRIVE gespeichert", "pfad", it.Path, "groesse", len(data))
	}
	return &it, existed, nil
}

func (d *OneDrive) simpleUpload(ctx context.Context, escPath, behavior string, data []byte) (*graphDriveItem, error) {
	resp, err := d.ms.Graph(ctx, http.MethodPut, "/me/drive/root:/"+escPath+":/content?@microsoft.graph.conflictBehavior="+behavior,
		bytes.NewReader(data), map[string]string{"Content-Type": "application/octet-stream"})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var g graphDriveItem
	if err := decodeJSON(resp.Body, &g); err != nil {
		return nil, err
	}
	return &g, nil
}

// sessionUpload lädt größere Dateien in Stücken hoch (Graph "upload session").
// Die Upload-URL ist vorab signiert; sie bekommt keinen Authorization-Header.
func (d *OneDrive) sessionUpload(ctx context.Context, escPath, behavior string, data []byte) (*graphDriveItem, error) {
	var session struct {
		UploadURL string `json:"uploadUrl"`
	}
	body := map[string]any{"item": map[string]any{"@microsoft.graph.conflictBehavior": behavior}}
	if err := d.ms.GraphJSON(ctx, http.MethodPost, "/me/drive/root:/"+escPath+":/createUploadSession", body, &session); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(session.UploadURL, "https://") {
		return nil, errors.New("Microsoft hat keine gültige Upload-URL geliefert")
	}
	total := len(data)
	for start := 0; start < total; start += uploadChunkBytes {
		end := min(start+uploadChunkBytes, total)
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, session.UploadURL, bytes.NewReader(data[start:end]))
		if err != nil {
			return nil, err
		}
		req.ContentLength = int64(end - start)
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, total))
		resp, err := d.ms.http.Do(req)
		if err != nil {
			return nil, fmt.Errorf("Upload-Teil %d–%d: %w", start, end, err)
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusAccepted:
			continue // weiterer Teil erwartet
		case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated:
			var g graphDriveItem
			if err := json.Unmarshal(raw, &g); err != nil {
				return nil, fmt.Errorf("Upload-Antwort unlesbar: %w", err)
			}
			return &g, nil
		case resp.StatusCode == http.StatusConflict:
			return nil, &GraphError{Status: resp.StatusCode, Code: "nameAlreadyExists", Message: "Datei existiert bereits"}
		default:
			return nil, &GraphError{Status: resp.StatusCode, Code: "uploadFailed", Message: firstLine(string(raw))}
		}
	}
	return nil, errors.New("Upload unvollständig")
}

// ResolveTargetPath: Ist target ein vorhandener Ordner oder endet auf "/", wird der
// Dateiname angehängt; sonst ist target bereits der vollständige Dateipfad.
func (d *OneDrive) ResolveTargetPath(ctx context.Context, target, fileName string) (string, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return "", errors.New("Zielpfad fehlt (Ordner oder vollständiger Pfad)")
	}
	if strings.HasSuffix(target, "/") {
		return strings.TrimSuffix(target, "/") + "/" + fileName, nil
	}
	if it, err := d.Item(ctx, target); err == nil && it.IsFolder {
		return strings.TrimSuffix(target, "/") + "/" + fileName, nil
	}
	return target, nil
}

// CreateFolder legt einen Ordner an, inklusive fehlender Zwischenebenen.
// Existiert er schon, ist das kein Fehler.
func (d *OneDrive) CreateFolder(ctx context.Context, path string) (*DriveItem, bool, error) {
	clean, err := cleanPath(path)
	if err != nil {
		return nil, false, err
	}
	if clean == "" {
		return nil, false, errors.New("Ordnerpfad fehlt")
	}
	parts := strings.Split(clean, "/")
	parentBase := "/me/drive/root"
	var current *DriveItem
	created := false
	for i, name := range parts {
		sofar := "/" + strings.Join(parts[:i+1], "/")
		if it, err := d.Item(ctx, sofar); err == nil {
			if !it.IsFolder {
				return nil, false, fmt.Errorf("%s ist eine Datei, kein Ordner", sofar)
			}
			current = it
		} else {
			var g graphDriveItem
			body := map[string]any{"name": name, "folder": map[string]any{}, "@microsoft.graph.conflictBehavior": "fail"}
			if err := d.ms.GraphJSON(ctx, http.MethodPost, parentBase+"/children", body, &g); err != nil {
				return nil, false, fmt.Errorf("Ordner %s anlegen: %w", sofar, err)
			}
			it := g.toItem()
			if it.Path == "" {
				it.Path = sofar
			}
			current = &it
			created = true
			slog.Info("DRIVE Ordner angelegt", "pfad", sofar)
		}
		parentBase = "/me/drive/items/" + url.PathEscape(current.ID)
	}
	return current, created, nil
}

// Move benennt um und/oder verschiebt. targetFolder ist ein Ordnerpfad oder eine Ordner-ID.
func (d *OneDrive) Move(ctx context.Context, ref, targetFolder, newName string) (*DriveItem, error) {
	it, err := d.Item(ctx, ref)
	if err != nil {
		return nil, err
	}
	if it.IsRoot {
		return nil, errors.New("die oberste Ebene von OneDrive kann nicht verschoben oder umbenannt werden")
	}
	newName = strings.TrimSpace(newName)
	targetFolder = strings.TrimSpace(targetFolder)
	if newName == "" && targetFolder == "" {
		return nil, errors.New("bitte new_name und/oder target_folder angeben")
	}
	body := map[string]any{}
	if newName != "" {
		if clean, err := cleanPath(newName); err != nil || clean == "" || strings.Contains(clean, "/") {
			return nil, fmt.Errorf("ungültiger neuer Name %q (kein Pfad, nur der Name)", newName)
		}
		body["name"] = newName
	}
	if targetFolder != "" {
		target, err := d.Item(ctx, targetFolder)
		if err != nil {
			return nil, fmt.Errorf("Zielordner: %w", err)
		}
		if !target.IsFolder {
			return nil, fmt.Errorf("Ziel %s ist kein Ordner", target.Label())
		}
		if it.IsFolder && it.Path != "" && target.Path != "" &&
			(target.Path == it.Path || strings.HasPrefix(target.Path+"/", it.Path+"/")) {
			return nil, errors.New("ein Ordner kann nicht in sich selbst verschoben werden")
		}
		body["parentReference"] = map[string]string{"id": target.ID}
	}
	var g graphDriveItem
	if err := d.ms.GraphJSON(ctx, http.MethodPatch, "/me/drive/items/"+url.PathEscape(it.ID), body, &g); err != nil {
		var ge *GraphError
		if errors.As(err, &ge) && ge.Status == http.StatusConflict {
			return nil, errors.New("am Ziel gibt es schon ein Element mit diesem Namen")
		}
		return nil, err
	}
	moved := g.toItem()
	if moved.Path == "" {
		// PATCH liefert den Pfad nicht immer mit; neu abfragen.
		if fresh, err := d.Item(ctx, moved.ID); err == nil {
			moved = *fresh
		}
	}
	slog.Info("DRIVE verschoben/umbenannt", "von", it.Label(), "nach", moved.Label())
	return &moved, nil
}

// Delete verschiebt ein Element in den OneDrive-Papierkorb (wiederherstellbar).
// Endgültiges Löschen (permanentDelete) wird absichtlich nicht angeboten.
func (d *OneDrive) Delete(ctx context.Context, ref string) (*DriveItem, error) {
	it, err := d.Item(ctx, ref)
	if err != nil {
		return nil, err
	}
	if it.IsRoot {
		return nil, errors.New("die oberste Ebene von OneDrive kann nicht gelöscht werden")
	}
	if err := d.reserveDelete(); err != nil {
		return nil, err
	}
	resp, err := d.ms.Graph(ctx, http.MethodDelete, "/me/drive/items/"+url.PathEscape(it.ID), nil, nil)
	if err != nil {
		d.releaseDelete()
		return nil, err
	}
	_ = resp.Body.Close()
	slog.Info("DRIVE gelöscht (Papierkorb)", "pfad", it.Label(), "ordner", it.IsFolder)
	return it, nil
}

// reserveDelete zählt Löschungen pro Kalendertag (Europe/Berlin). Der Zähler liegt im
// Speicher und beginnt nach einem Neustart neu; als Bremse gegen Massenlöschungen reicht das.
func (d *OneDrive) reserveDelete() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	today := time.Now().In(d.loc).Format("2006-01-02")
	if d.deleteDay != today {
		d.deleteDay = today
		d.deleteUsed = 0
	}
	if d.deleteUsed >= d.deleteLimit {
		slog.Warn("DRIVE Löschlimit erreicht", "limit", d.deleteLimit)
		return fmt.Errorf("Tageslimit von %d Löschungen erreicht. Weitere Löschungen sind erst morgen möglich", d.deleteLimit)
	}
	d.deleteUsed++
	return nil
}

func (d *OneDrive) releaseDelete() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.deleteUsed > 0 {
		d.deleteUsed--
	}
}

func notFoundHint(err error, ref string) error {
	var ge *GraphError
	if errors.As(err, &ge) && ge.Status == http.StatusNotFound {
		return fmt.Errorf("%q nicht gefunden", ref)
	}
	return err
}
