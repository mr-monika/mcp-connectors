package service

import (
	"testing"
	"time"
)

func TestOneTimeLinks(t *testing.T) {
	u := NewUploadLinks()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	u.now = func() time.Time { return now }

	if _, err := CreateUpload(u, "/a/../b.pdf", false); err == nil {
		t.Fatal("Pfad mit .. muss abgelehnt werden")
	}
	tok, err := CreateUpload(u, "/Projekte/x.pdf", true)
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

	tok, _ = CreateUpload(u, "/y.pdf", false)
	now = now.Add(LinkTTL + time.Second)
	if _, ok := u.Take(tok); ok {
		t.Fatal("abgelaufener Token akzeptiert")
	}

	for i := 0; i < maxOpenLinks; i++ {
		if _, err := CreateUpload(u, "/z.pdf", false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := CreateUpload(u, "/z.pdf", false); err == nil {
		t.Fatal("Obergrenze offener Links greift nicht")
	}
}
