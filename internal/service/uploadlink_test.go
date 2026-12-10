package service

import (
	"testing"
	"time"
)

func TestUploadLinks(t *testing.T) {
	u := NewUploadLinks()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	u.now = func() time.Time { return now }

	if _, err := u.Create("/a/../b.pdf", false); err == nil {
		t.Fatal("Pfad mit .. muss abgelehnt werden")
	}
	tok, err := u.Create("/Projekte/x.pdf", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := u.Take("falsch"); ok {
		t.Fatal("falscher Token akzeptiert")
	}
	tgt, ok := u.Take(tok)
	if !ok || tgt.Path != "/Projekte/x.pdf" || !tgt.Overwrite {
		t.Fatalf("Take: %v %+v", ok, tgt)
	}
	if _, ok := u.Take(tok); ok {
		t.Fatal("Token zweimal benutzbar")
	}

	tok, _ = u.Create("/y.pdf", false)
	now = now.Add(UploadLinkTTL + time.Second)
	if _, ok := u.Take(tok); ok {
		t.Fatal("abgelaufener Token akzeptiert")
	}

	for i := 0; i < maxOpenUploadLinks; i++ {
		if _, err := u.Create("/z.pdf", false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := u.Create("/z.pdf", false); err == nil {
		t.Fatal("Obergrenze offener Links greift nicht")
	}
}
