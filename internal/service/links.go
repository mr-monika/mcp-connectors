package service

import (
	"errors"
	"sync"
	"time"
)

// Einmal-Links für Upload und Download: Claude erzeugt über ein MCP-Werkzeug einen Link und
// nutzt ihn per HTTP aus seiner Arbeitsumgebung (ohne den Umweg über den Chat).
// Der Token ist 256 Bit zufällig, wird nur als Hash gehalten, gilt einmal und kurz.

const (
	LinkTTL      = 15 * time.Minute
	maxOpenLinks = 20
)

type OneTimeLinks[T any] struct {
	mu    sync.Mutex
	links map[string]linkEntry[T] // Schlüssel: HashToken(token)
	now   func() time.Time
}

type linkEntry[T any] struct {
	target  T
	expires time.Time
}

func NewOneTimeLinks[T any]() *OneTimeLinks[T] {
	return &OneTimeLinks[T]{links: map[string]linkEntry[T]{}, now: time.Now}
}

// Create legt einen neuen Einmal-Token für target an.
func (l *OneTimeLinks[T]) Create(target T) (string, error) {
	token, err := RandomToken(32)
	if err != nil {
		return "", err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	for k, e := range l.links {
		if now.After(e.expires) {
			delete(l.links, k)
		}
	}
	if len(l.links) >= maxOpenLinks {
		return "", errors.New("zu viele offene Links, bitte in 15 Minuten erneut versuchen")
	}
	l.links[string(HashToken(token))] = linkEntry[T]{target: target, expires: now.Add(LinkTTL)}
	return token, nil
}

// Take löst einen Token ein. Er ist danach verbraucht, auch wenn die Übertragung scheitert.
func (l *OneTimeLinks[T]) Take(token string) (T, bool) {
	var zero T
	if token == "" {
		return zero, false
	}
	key := string(HashToken(token))
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.links[key]
	if !ok {
		return zero, false
	}
	delete(l.links, key)
	if l.now().After(e.expires) {
		return zero, false
	}
	return e.target, true
}

// UploadTarget: wohin eine hochgeladene Datei gespeichert wird.
type UploadTarget struct {
	Path      string
	Overwrite bool
}

type UploadLinks = OneTimeLinks[UploadTarget]

func NewUploadLinks() *UploadLinks { return NewOneTimeLinks[UploadTarget]() }

// CreateUpload prüft den Zielpfad und legt einen Upload-Link an.
func CreateUpload(l *UploadLinks, path string, overwrite bool) (string, error) {
	clean, err := cleanPath(path)
	if err != nil {
		return "", err
	}
	if clean == "" {
		return "", errors.New("Pfad bzw. Dateiname fehlt")
	}
	return l.Create(UploadTarget{Path: path, Overwrite: overwrite})
}

// DownloadTarget: welches Element ausgeliefert wird (über die ID, damit Umbenennen nichts stört).
type DownloadTarget struct {
	Item       DriveItem
	ConvertJPG bool // HEIC/HEIF-Fotos als JPG ausliefern
}

type DownloadLinks = OneTimeLinks[DownloadTarget]

func NewDownloadLinks() *DownloadLinks { return NewOneTimeLinks[DownloadTarget]() }

// MaxUploadBytes ist die Obergrenze für eine hochgeladene Datei.
func MaxUploadBytes() int64 { return maxUploadBytes }
