package service

import (
	"archive/zip"
	"bytes"
	"strings"
	"testing"
)

func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDocx(t *testing.T) {
	data := makeZip(t, map[string]string{
		"word/document.xml": `<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>` +
			`<w:p><w:r><w:t>Hallo</w:t></w:r><w:r><w:tab/><w:t>Welt</w:t></w:r></w:p><w:p><w:r><w:t>Zeile 2 äöü</w:t></w:r></w:p></w:body></w:document>`,
	})
	ex, err := ExtractContent("brief.docx", "", data)
	if err != nil {
		t.Fatal(err)
	}
	if ex.Text != "Hallo\tWelt\nZeile 2 äöü\n" {
		t.Fatalf("unerwartet: %q", ex.Text)
	}
}

func TestXlsx(t *testing.T) {
	data := makeZip(t, map[string]string{
		"xl/workbook.xml": `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">` +
			`<sheets><sheet name="Kosten" sheetId="1" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
			`<Relationship Id="rId1" Type="x" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/sharedStrings.xml": `<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><si><t>Posten</t></si><si><t>Betrag</t></si><si><r><t>Hei</t></r><r><t>zung</t></r></si></sst>`,
		"xl/worksheets/sheet1.xml": `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>` +
			`<row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>1</v></c></row>` +
			`<row r="2"><c r="A2" t="s"><v>2</v></c><c r="C2"><v>1234.5</v></c></row>` +
			`</sheetData></worksheet>`,
	})
	ex, err := ExtractContent("kosten.xlsx", "", data)
	if err != nil {
		t.Fatal(err)
	}
	want := "\n--- Blatt: Kosten ---\nPosten\tBetrag\nHeizung\t\t1234.5\n"
	if ex.Text != want {
		t.Fatalf("got %q\nwant %q", ex.Text, want)
	}
}

func TestHTMLToText(t *testing.T) {
	in := `<html><head><style>p{}</style></head><body><p>Hallo&nbsp;Andreas,</p><div>Gru&szlig;<br>Team</div><script>alert(1)</script></body></html>`
	got := HTMLToText(in)
	if got != "Hallo Andreas,\nGruß\nTeam" {
		t.Fatalf("got %q", got)
	}
}

func TestWindows1252Fallback(t *testing.T) {
	ex, err := ExtractContent("alt.txt", "", []byte{'G', 'r', 0xFC, 0xDF, 'e'})
	if err != nil {
		t.Fatal(err)
	}
	if ex.Text != "Grüße" {
		t.Fatalf("got %q", ex.Text)
	}
}

func TestUnsupportedType(t *testing.T) {
	if _, err := ExtractContent("archiv.rar", "", []byte("x")); err == nil {
		t.Fatal("erwarteter Fehler für .rar")
	}
}

func TestBrokenPDFDoesNotPanic(t *testing.T) {
	_, err := ExtractContent("kaputt.pdf", "", []byte("%PDF-1.4 kaputt"))
	if err == nil {
		t.Fatal("erwarteter Fehler für kaputtes PDF")
	}
}

func TestIMAPID(t *testing.T) {
	id := makeIMAPID(17, 4821, "INBOX.Mit:Doppelpunkt")
	v, u, f, err := parseIMAPID(id)
	if err != nil || v != 17 || u != 4821 || f != "INBOX.Mit:Doppelpunkt" {
		t.Fatalf("Roundtrip fehlgeschlagen: %v %v %q %v", v, u, f, err)
	}
	if _, _, _, err := parseIMAPID("quatsch"); err == nil {
		t.Fatal("ungültige ID akzeptiert")
	}
}

func TestParseMailMultipart(t *testing.T) {
	raw := strings.ReplaceAll(`From: Kunde <kunde@example.org>
To: info@mnr-energieberatung.de
Subject: =?utf-8?q?Anfrage_W=C3=A4rmepumpe?=
Message-ID: <abc@example.org>
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary="XX"

--XX
Content-Type: text/plain; charset=iso-8859-1
Content-Transfer-Encoding: quoted-printable

Gr=FC=DFe aus Friedrichshafen
--XX
Content-Type: application/pdf; name="plan.pdf"
Content-Disposition: attachment; filename="plan.pdf"
Content-Transfer-Encoding: base64

JVBERi0xLjQ=
--XX--
`, "\n", "\r\n")
	p, err := parseMail([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	subj, _ := p.header.Subject()
	if subj != "Anfrage Wärmepumpe" {
		t.Errorf("Betreff: %q", subj)
	}
	if strings.TrimSpace(p.text) != "Grüße aus Friedrichshafen" {
		t.Errorf("Text: %q", p.text)
	}
	if len(p.attachments) != 1 || p.attachments[0].Name != "plan.pdf" || string(p.attachments[0].Data) != "%PDF-1.4" {
		t.Errorf("Anhänge: %+v", p.attachments)
	}
}

func TestCleanAddresses(t *testing.T) {
	got, err := cleanAddresses([]string{" a@b.de, c@d.de ", ""})
	if err != nil || len(got) != 2 {
		t.Fatalf("got %v %v", got, err)
	}
	if _, err := cleanAddresses([]string{"x@y.de\r\nBcc: evil@z.de"}); err == nil {
		t.Fatal("Header-Injection nicht abgefangen")
	}
}

func TestEscapePath(t *testing.T) {
	got, err := escapePath("/Dokumente/Angebot #3.pdf")
	if err != nil || got != "Dokumente/Angebot%20%233.pdf" {
		t.Fatalf("got %q %v", got, err)
	}
	if _, err := escapePath("/a/../b"); err == nil {
		t.Fatal(".. nicht abgelehnt")
	}
}

func TestCleanPath(t *testing.T) {
	cases := map[string]string{
		"/Dokumente//2026/ Angebot.pdf ": "Dokumente/2026/Angebot.pdf",
		"/":                              "",
		"a/b/":                           "a/b",
	}
	for in, want := range cases {
		got, err := cleanPath(in)
		if err != nil || got != want {
			t.Errorf("cleanPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"/a/../b", "/a/./b", "/x/da:tei", "/ne?in"} {
		if _, err := cleanPath(bad); err == nil {
			t.Errorf("cleanPath(%q) hätte abgelehnt werden müssen", bad)
		}
	}
}

func TestDeleteLimit(t *testing.T) {
	d := NewOneDrive(nil, "Claude-Ablage", 2, nil)
	if d.reserveDelete() != nil || d.reserveDelete() != nil {
		t.Fatal("die ersten beiden Löschungen müssen erlaubt sein")
	}
	if d.reserveDelete() == nil {
		t.Fatal("die dritte Löschung muss am Limit scheitern")
	}
	d.releaseDelete() // fehlgeschlagene Löschung zählt nicht
	if d.reserveDelete() != nil {
		t.Fatal("nach Freigabe muss wieder eine Löschung möglich sein")
	}
}
