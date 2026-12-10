package service

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ledongthuc/pdf"
	"golang.org/x/text/encoding/charmap"
)

const (
	maxDownloadBytes = 25 << 20 // 25 MB
	maxImageBytes    = 4 << 20  // größere Bilder schickt claude.ai nicht ans Modell
)

// Extracted ist entweder Text oder ein Bild.
type Extracted struct {
	Text      string
	ImageData []byte
	ImageMIME string
}

var imageTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp",
}

var plainTextExt = map[string]bool{
	".txt": true, ".md": true, ".csv": true, ".tsv": true, ".json": true, ".xml": true,
	".log": true, ".ini": true, ".yaml": true, ".yml": true, ".eml": true, ".ics": true,
	".vcf": true, ".sql": true, ".go": true, ".py": true, ".js": true, ".css": true, ".sh": true,
}

// ExtractContent macht aus einer Datei etwas, das Claude lesen kann.
func ExtractContent(name, contentType string, data []byte) (*Extracted, error) {
	ext := strings.ToLower(path.Ext(name))
	ct := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))

	if mime, ok := imageTypes[ext]; ok || strings.HasPrefix(ct, "image/") {
		if mime == "" {
			mime = ct
		}
		if len(data) > maxImageBytes {
			return nil, fmt.Errorf("Bild ist zu groß für die Anzeige (%s, Grenze %s)", humanSize(int64(len(data))), humanSize(maxImageBytes))
		}
		return &Extracted{ImageData: data, ImageMIME: mime}, nil
	}

	switch {
	case ext == ".pdf" || ct == "application/pdf":
		text, err := pdfText(data)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(text) == "" {
			return nil, ErrScannedPDF
		}
		return &Extracted{Text: text}, nil
	case ext == ".docx":
		text, err := docxText(data)
		return &Extracted{Text: text}, err
	case ext == ".xlsx":
		text, err := xlsxText(data)
		return &Extracted{Text: text}, err
	case ext == ".pptx":
		text, err := pptxText(data)
		return &Extracted{Text: text}, err
	case ext == ".html" || ext == ".htm" || ct == "text/html":
		return &Extracted{Text: HTMLToText(decodeText(data))}, nil
	case plainTextExt[ext] || strings.HasPrefix(ct, "text/") || ct == "application/json":
		return &Extracted{Text: decodeText(data)}, nil
	}
	return nil, fmt.Errorf("Dateityp %q kann nicht als Text gelesen werden (unterstützt: PDF, Word, Excel, PowerPoint, Text, HTML, Bilder)", ext)
}

// decodeText nimmt UTF-8 an und fällt auf Windows-1252 zurück (alte deutsche Textdateien).
func decodeText(data []byte) string {
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	if utf8.Valid(data) {
		return string(data)
	}
	out, err := charmap.Windows1252.NewDecoder().Bytes(data)
	if err != nil {
		return strings.ToValidUTF8(string(data), "?")
	}
	return string(out)
}

// pdfText liest die Textebene. Die Bibliothek kann bei kaputten PDFs paniken; das fangen wir ab.
func pdfText(data []byte) (text string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("PDF konnte nicht gelesen werden: %v", r)
		}
	}()
	r, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("PDF öffnen: %w", err)
	}
	var b strings.Builder
	hasText := false
	for i := 1; i <= r.NumPage(); i++ {
		p := r.Page(i)
		if p.V.IsNull() {
			continue
		}
		pageText, err := p.GetPlainText(nil)
		if err != nil {
			continue
		}
		if strings.TrimSpace(pageText) != "" {
			hasText = true
		}
		fmt.Fprintf(&b, "\n--- Seite %d ---\n%s", i, pageText)
	}
	if !hasText {
		return "", nil // nur Seitenköpfe, kein Inhalt: wie ein Scan behandeln
	}
	return b.String(), nil
}

func openZip(data []byte) (*zip.Reader, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("Office-Datei öffnen: %w", err)
	}
	return zr, nil
}

func readZipFile(zr *zip.Reader, name string) ([]byte, error) {
	for _, f := range zr.File {
		if f.Name == name {
			if f.UncompressedSize64 > 100<<20 {
				return nil, errors.New("Office-Datei ist entpackt zu groß")
			}
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			return io.ReadAll(io.LimitReader(rc, 100<<20))
		}
	}
	return nil, fmt.Errorf("%s fehlt in der Datei", name)
}

// ooxmlText sammelt Text aus Elementen mit lokalem Namen textElem und setzt Zeilenumbrüche
// nach Absätzen (paraElem).
func ooxmlText(raw []byte, textElem, paraElem string) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var b strings.Builder
	inText := false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return b.String(), fmt.Errorf("XML lesen: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case textElem:
				inText = true
			case "tab":
				b.WriteString("\t")
			case "br", "cr":
				b.WriteString("\n")
			}
		case xml.EndElement:
			switch t.Name.Local {
			case textElem:
				inText = false
			case paraElem:
				b.WriteString("\n")
			}
		case xml.CharData:
			if inText {
				b.Write(t)
			}
		}
	}
	return b.String(), nil
}

func docxText(data []byte) (string, error) {
	zr, err := openZip(data)
	if err != nil {
		return "", err
	}
	raw, err := readZipFile(zr, "word/document.xml")
	if err != nil {
		return "", err
	}
	return ooxmlText(raw, "t", "p")
}

var slideNum = regexp.MustCompile(`^ppt/slides/slide(\d+)\.xml$`)

func pptxText(data []byte) (string, error) {
	zr, err := openZip(data)
	if err != nil {
		return "", err
	}
	type slide struct {
		n    int
		name string
	}
	var slides []slide
	for _, f := range zr.File {
		if m := slideNum.FindStringSubmatch(f.Name); m != nil {
			n, _ := strconv.Atoi(m[1])
			slides = append(slides, slide{n, f.Name})
		}
	}
	sort.Slice(slides, func(i, j int) bool { return slides[i].n < slides[j].n })
	var b strings.Builder
	for _, s := range slides {
		raw, err := readZipFile(zr, s.name)
		if err != nil {
			return b.String(), err
		}
		text, err := ooxmlText(raw, "t", "p")
		if err != nil {
			return b.String(), err
		}
		fmt.Fprintf(&b, "\n--- Folie %d ---\n%s", s.n, text)
	}
	return b.String(), nil
}

// xlsxText gibt jedes Blatt als tabulatorgetrennte Zeilen aus.
func xlsxText(data []byte) (string, error) {
	zr, err := openZip(data)
	if err != nil {
		return "", err
	}

	var shared []string
	if raw, err := readZipFile(zr, "xl/sharedStrings.xml"); err == nil {
		var sst struct {
			SI []struct {
				T string `xml:"t"`
				R []struct {
					T string `xml:"t"`
				} `xml:"r"`
			} `xml:"si"`
		}
		if err := xml.Unmarshal(raw, &sst); err != nil {
			return "", fmt.Errorf("Excel-Texte lesen: %w", err)
		}
		for _, si := range sst.SI {
			s := si.T
			for _, r := range si.R {
				s += r.T
			}
			shared = append(shared, s)
		}
	}

	// Blattnamen und Reihenfolge aus workbook.xml + Beziehungen
	wbRaw, err := readZipFile(zr, "xl/workbook.xml")
	if err != nil {
		return "", err
	}
	var wb struct {
		Sheets []struct {
			Name string `xml:"name,attr"`
			RID  string `xml:"http://schemas.openxmlformats.org/officeDocument/2006/relationships id,attr"`
		} `xml:"sheets>sheet"`
	}
	if err := xml.Unmarshal(wbRaw, &wb); err != nil {
		return "", fmt.Errorf("Excel-Arbeitsmappe lesen: %w", err)
	}
	relRaw, err := readZipFile(zr, "xl/_rels/workbook.xml.rels")
	if err != nil {
		return "", err
	}
	var rels struct {
		Rel []struct {
			ID     string `xml:"Id,attr"`
			Target string `xml:"Target,attr"`
		} `xml:"Relationship"`
	}
	if err := xml.Unmarshal(relRaw, &rels); err != nil {
		return "", fmt.Errorf("Excel-Beziehungen lesen: %w", err)
	}
	targets := map[string]string{}
	for _, r := range rels.Rel {
		t := strings.TrimPrefix(r.Target, "/")
		if !strings.HasPrefix(t, "xl/") {
			t = "xl/" + t
		}
		targets[r.ID] = t
	}

	var b strings.Builder
	for _, sh := range wb.Sheets {
		raw, err := readZipFile(zr, targets[sh.RID])
		if err != nil {
			continue
		}
		var ws struct {
			Rows []struct {
				Cells []struct {
					Ref    string `xml:"r,attr"`
					Type   string `xml:"t,attr"`
					V      string `xml:"v"`
					Inline struct {
						T string `xml:"t"`
					} `xml:"is"`
				} `xml:"c"`
			} `xml:"sheetData>row"`
		}
		if err := xml.Unmarshal(raw, &ws); err != nil {
			return b.String(), fmt.Errorf("Excel-Blatt %q lesen: %w", sh.Name, err)
		}
		fmt.Fprintf(&b, "\n--- Blatt: %s ---\n", sh.Name)
		for _, row := range ws.Rows {
			var cells []string
			col := 0
			for _, c := range row.Cells {
				// Leere Spalten auffüllen, damit Tabulatoren zur Spalte passen.
				target := columnIndex(c.Ref)
				for target > col {
					cells = append(cells, "")
					col++
				}
				val := c.V
				switch c.Type {
				case "s":
					if i, err := strconv.Atoi(c.V); err == nil && i >= 0 && i < len(shared) {
						val = shared[i]
					}
				case "inlineStr":
					val = c.Inline.T
				case "b":
					val = map[string]string{"1": "WAHR", "0": "FALSCH"}[c.V]
				}
				cells = append(cells, strings.ReplaceAll(val, "\n", " "))
				col++
			}
			b.WriteString(strings.Join(cells, "\t"))
			b.WriteString("\n")
		}
	}
	return b.String(), nil
}

// columnIndex wandelt "C7" in 2 um (0-basiert). Ohne Referenz: -1 (= keine Auffüllung).
func columnIndex(ref string) int {
	n := 0
	for _, r := range ref {
		if r < 'A' || r > 'Z' {
			break
		}
		n = n*26 + int(r-'A'+1)
	}
	return n - 1
}

var (
	reScriptStyle = regexp.MustCompile(`(?is)<(script|style|head)[^>]*>.*?</(script|style|head)>`)
	reBlockTags   = regexp.MustCompile(`(?i)<\s*(br|/p|/div|/tr|/h[1-6]|/li|/table|hr)[^>]*>`)
	reCellTags    = regexp.MustCompile(`(?i)<\s*/t[dh]\s*>`)
	reTags        = regexp.MustCompile(`(?s)<[^>]*>`)
	reSpaces      = regexp.MustCompile(`[ \t\x{00A0}]+`)
	reBlankLines  = regexp.MustCompile(`\n\s*\n\s*\n+`)
)

// HTMLToText macht aus HTML-Mails lesbaren Text. Bewusst einfach gehalten.
func HTMLToText(s string) string {
	s = reScriptStyle.ReplaceAllString(s, "")
	s = reBlockTags.ReplaceAllString(s, "\n")
	s = reCellTags.ReplaceAllString(s, "\t")
	s = reTags.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = reSpaces.ReplaceAllString(s, " ")
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	s = strings.Join(lines, "\n")
	s = reBlankLines.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d Byte", n)
	}
}

func decodeJSON(r io.Reader, out any) error {
	return json.NewDecoder(io.LimitReader(r, 32<<20)).Decode(out)
}
