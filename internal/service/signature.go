package service

import (
	"bytes"
	"embed"
	"fmt"
	"html"
	"io"
	"mime"
	"strings"
	"time"

	"github.com/emersion/go-message"
	"github.com/emersion/go-message/mail"
)

// Signaturen sind fest eingebaut (Quelle: Projekt mnr-energieberatung, vorlagen/signatur.html).
// Bilder hängen als Inline-Anhang in der Mail (cid:), damit sie auch bei blockierten
// externen Bildern zu sehen sind.

//go:embed signatures
var signatureFS embed.FS

type Signature struct {
	Name   string
	HTML   string
	Text   string
	Images []inlineImage
}

type inlineImage struct {
	CID  string
	File string
	Data []byte
}

// LoadSignature lädt eine eingebaute Signatur. Leerer Name = keine Signatur.
func LoadSignature(name string) (*Signature, error) {
	switch name {
	case "":
		return nil, nil
	case "mnr":
		sig := &Signature{Name: name}
		files := map[string]*string{"signatures/mnr.html": &sig.HTML, "signatures/mnr.txt": &sig.Text}
		for f, dst := range files {
			raw, err := signatureFS.ReadFile(f)
			if err != nil {
				return nil, err
			}
			*dst = strings.TrimSpace(string(raw))
		}
		for _, img := range []struct{ cid, file string }{{"mnr-logo", "mnr-logo.png"}, {"mnr-siegel", "mnr-siegel.png"}, {"mnr-beraternummer", "mnr-beraternummer.png"}} {
			raw, err := signatureFS.ReadFile("signatures/" + img.file)
			if err != nil {
				return nil, err
			}
			sig.Images = append(sig.Images, inlineImage{CID: img.cid, File: img.file, Data: raw})
		}
		return sig, nil
	}
	return nil, fmt.Errorf("unbekannte Signatur %q (verfügbar: mnr)", name)
}

// draftQuote ist die zitierte Original-Mail bei Antworten.
type draftQuote struct {
	Date time.Time
	From string
	Text string
}

// buildDraftBody schreibt den Mail-Körper unter hdr: ohne Signatur als reinen Text,
// mit Signatur als multipart/alternative (Text + HTML mit eingebetteten Bildern).
func buildDraftBody(w io.Writer, hdr mail.Header, body string, quote *draftQuote, sig *Signature) error {
	body = strings.TrimRight(strings.ReplaceAll(body, "\r\n", "\n"), "\n ")

	if sig == nil {
		text := body
		if quote != nil {
			text += "\n\n" + quoteText(quote.Date, quote.From, quote.Text)
		}
		hdr.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
		hdr.Set("Content-Transfer-Encoding", "quoted-printable")
		iw, err := mail.CreateSingleInlineWriter(w, hdr)
		if err != nil {
			return err
		}
		if _, err := io.WriteString(iw, text); err != nil {
			return err
		}
		return iw.Close()
	}

	// Textfassung: Signatur nach dem üblichen Trenner "-- ".
	text := body + "\n\n-- \n" + sig.Text + "\n"
	if quote != nil {
		text += "\n" + quoteText(quote.Date, quote.From, quote.Text)
	}

	// HTML-Fassung
	var hb strings.Builder
	hb.WriteString(`<!DOCTYPE html><html><head><meta charset="utf-8"></head>` +
		`<body style="font-family:Arial,Helvetica,sans-serif; font-size:13px; line-height:1.5; color:#16150f;">`)
	hb.WriteString(textToHTML(body))
	hb.WriteString(`<br>`)
	hb.WriteString(sig.HTML)
	if quote != nil {
		hb.WriteString(`<br><div style="font-family:Arial,Helvetica,sans-serif; font-size:13px; color:#3c382c;">`)
		hb.WriteString(html.EscapeString(quoteIntro(quote.Date, quote.From)))
		hb.WriteString(`</div><blockquote style="margin:4px 0 0 0; padding:0 0 0 10px; border-left:2px solid #c8c2b4; color:#3c382c;">`)
		hb.WriteString(textToHTML(quote.Text))
		hb.WriteString(`</blockquote>`)
	}
	hb.WriteString(`</body></html>`)

	hdr.SetContentType("multipart/alternative", nil)
	mw, err := message.CreateWriter(w, hdr.Header)
	if err != nil {
		return err
	}

	var th message.Header
	th.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
	th.Set("Content-Transfer-Encoding", "quoted-printable")
	if err := writePart(mw, th, []byte(text)); err != nil {
		return err
	}

	var rh message.Header
	rh.SetContentType("multipart/related", map[string]string{"type": "text/html"})
	rw, err := mw.CreatePart(rh)
	if err != nil {
		return err
	}
	var hh message.Header
	hh.SetContentType("text/html", map[string]string{"charset": "utf-8"})
	hh.Set("Content-Transfer-Encoding", "quoted-printable")
	if err := writePart(rw, hh, []byte(hb.String())); err != nil {
		return err
	}
	for _, img := range sig.Images {
		var ih message.Header
		ih.SetContentType("image/png", map[string]string{"name": img.File})
		ih.Set("Content-Transfer-Encoding", "base64")
		ih.Set("Content-ID", "<"+img.CID+">")
		ih.Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": img.File}))
		if err := writePart(rw, ih, img.Data); err != nil {
			return err
		}
	}
	if err := rw.Close(); err != nil {
		return err
	}
	return mw.Close()
}

func writePart(parent *message.Writer, h message.Header, data []byte) error {
	pw, err := parent.CreatePart(h)
	if err != nil {
		return err
	}
	if _, err := io.Copy(pw, bytes.NewReader(data)); err != nil {
		return err
	}
	return pw.Close()
}

// textToHTML macht aus Klartext HTML: Absätze bei Leerzeilen, sonst Zeilenumbrüche.
func textToHTML(s string) string {
	var b strings.Builder
	for _, para := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n\n") {
		if strings.TrimSpace(para) == "" {
			continue
		}
		b.WriteString(`<p style="margin:0 0 12px 0;">`)
		b.WriteString(strings.ReplaceAll(html.EscapeString(para), "\n", "<br>"))
		b.WriteString(`</p>`)
	}
	return b.String()
}

func quoteIntro(date time.Time, from string) string {
	if !date.IsZero() {
		return fmt.Sprintf("Am %s schrieb %s:", date.Format("02.01.2006 15:04"), from)
	}
	return from + " schrieb:"
}
