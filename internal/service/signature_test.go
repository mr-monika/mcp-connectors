package service

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-message/mail"
)

func TestDraftWithSignature(t *testing.T) {
	sig, err := LoadSignature("mnr")
	if err != nil {
		t.Fatal(err)
	}
	var hdr mail.Header
	hdr.SetAddressList("From", []*mail.Address{{Name: "MNR Energieberatung", Address: "info@mnr-energieberatung.de"}})
	hdr.SetAddressList("To", []*mail.Address{{Address: "kunde@example.com"}})
	hdr.SetSubject("Re: Angebot")
	quote := &draftQuote{Date: time.Date(2026, 12, 10, 9, 30, 0, 0, time.UTC), From: "Kunde <kunde@example.com>", Text: "Hallo,\n<b>bitte</b> Angebot."}

	var buf bytes.Buffer
	if err := buildDraftBody(&buf, hdr, "Hallo Herr Kunde,\n\nanbei das Angebot.\n\nViele Grüße\nAndreas Monninger", quote, sig); err != nil {
		t.Fatal(err)
	}
	if p := os.Getenv("DRAFT_EML"); p != "" {
		_ = os.WriteFile(p, buf.Bytes(), 0o644)
	}

	pm, err := parseMail(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"anbei das Angebot", "-- \nAndreas Monninger", "Beraternummer EB883724", "> <b>bitte</b> Angebot."} {
		if !strings.Contains(strings.ReplaceAll(pm.text, "\r\n", "\n"), want) {
			t.Errorf("Text enthält %q nicht:\n%s", want, pm.text)
		}
	}
	raw := strings.ReplaceAll(buf.String(), "=\r\n", "") // weiche Zeilenumbrüche (quoted-printable) entfernen
	for _, want := range []string{"multipart/alternative", "multipart/related", "Content-Id: <mnr-logo>", "Content-Id: <mnr-siegel>", "Content-Id: <mnr-beraternummer>", "cid:mnr-beraternummer"} {
		if !strings.Contains(raw, want) {
			t.Errorf("Mail enthält %q nicht", want)
		}
	}
	// Zitat muss im HTML maskiert sein
	if strings.Contains(raw, "<b>bitte</b>") && !strings.Contains(raw, "&lt;b&gt;bitte") {
		t.Error("Zitat nicht maskiert")
	}
}

func TestDraftWithoutSignature(t *testing.T) {
	var hdr mail.Header
	hdr.SetSubject("Test")
	var buf bytes.Buffer
	if err := buildDraftBody(&buf, hdr, "Nur Text", nil, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "text/plain") || strings.Contains(buf.String(), "multipart") {
		t.Fatalf("erwartet reinen Text:\n%s", buf.String())
	}
}
