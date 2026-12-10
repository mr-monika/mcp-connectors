package service

import (
	"errors"
	"sync"
	"time"
)

// Einmal-Upload-Links: Claude erzeugt über das MCP-Werkzeug einen Link für genau einen Zielpfad
// und lädt die Datei dann per HTTP hoch (aus seiner Arbeitsumgebung, ohne den Umweg über den Chat).
// Der Token ist 256 Bit zufällig, wird nur als Hash gehalten, gilt einmal und kurz.

const (
	UploadLinkTTL      = 15 * time.Minute
	maxOpenUploadLinks = 20
)

type UploadTarget struct {
	Path      string
	Overwrite bool
	expires   time.Time
}

type UploadLinks struct {
	mu    sync.Mutex
	links map[string]UploadTarget // Schlüssel: HashToken(token)
	now   func() time.Time
}

func NewUploadLinks() *UploadLinks {
	return &UploadLinks{links: map[string]UploadTarget{}, now: time.Now}
}

// Create prüft den Pfad und liefert einen neuen Einmal-Token.
func (u *UploadLinks) Create(path string, overwrite bool) (string, error) {
	clean, err := cleanPath(path)
	if err != nil {
		return "", err
	}
	if clean == "" {
		return "", errors.New("Pfad bzw. Dateiname fehlt")
	}
	token, err := RandomToken(32)
	if err != nil {
		return "", err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.now()
	for k, t := range u.links {
		if now.After(t.expires) {
			delete(u.links, k)
		}
	}
	if len(u.links) >= maxOpenUploadLinks {
		return "", errors.New("zu viele offene Upload-Links, bitte in 15 Minuten erneut versuchen")
	}
	u.links[string(HashToken(token))] = UploadTarget{Path: path, Overwrite: overwrite, expires: now.Add(UploadLinkTTL)}
	return token, nil
}

// Take löst einen Token ein. Er ist danach verbraucht, auch wenn der Upload scheitert.
func (u *UploadLinks) Take(token string) (UploadTarget, bool) {
	if token == "" {
		return UploadTarget{}, false
	}
	key := string(HashToken(token))
	u.mu.Lock()
	defer u.mu.Unlock()
	t, ok := u.links[key]
	if !ok {
		return UploadTarget{}, false
	}
	delete(u.links, key)
	if u.now().After(t.expires) {
		return UploadTarget{}, false
	}
	return t, true
}

// MaxUploadBytes ist die Obergrenze für eine hochgeladene Datei.
func MaxUploadBytes() int64 { return maxUploadBytes }
