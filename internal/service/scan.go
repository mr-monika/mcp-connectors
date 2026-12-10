package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"io"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
)

// Gescannte PDFs haben keine Textebene, sondern ein Bild pro Seite. Diese Bilder geben wir
// Claude direkt; Claude liest sie selbst. Keine Texterkennung auf dem Server.

// ErrScannedPDF meldet ein PDF ohne Textebene.
var ErrScannedPDF = errors.New("das PDF enthält keinen auslesbaren Text (vermutlich ein Scan)")

const (
	ScanPagesPerCall = 4
	scanMaxSide      = 2000 // längere Kante in Pixeln; Claude verkleinert größere Bilder ohnehin
)

type ScanPage struct {
	Page int
	Data []byte
	MIME string
}

// ScanPages liefert die Seitenbilder ab Seite from (1-basiert), höchstens ScanPagesPerCall Stück.
func ScanPages(ctx context.Context, data []byte, from int) (pages []ScanPage, total int, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("Scan-PDF konnte nicht gelesen werden: %v", r)
		}
	}()
	conf := model.NewStatelessConfiguration()
	conf.ValidationMode = model.ValidationRelaxed

	total, err = api.PageCount(ctx, bytes.NewReader(data), conf)
	if err != nil {
		return nil, 0, fmt.Errorf("PDF öffnen: %w", err)
	}
	if from < 1 {
		from = 1
	}
	if from > total {
		return nil, total, fmt.Errorf("Seite %d gibt es nicht, das PDF hat %d Seiten", from, total)
	}
	to := min(from+ScanPagesPerCall-1, total)

	perPage, err := api.ExtractImagesRaw(ctx, bytes.NewReader(data), []string{fmt.Sprintf("%d-%d", from, to)}, conf)
	if err != nil && len(perPage) == 0 {
		return nil, total, fmt.Errorf("Bilder aus dem PDF lesen: %w", err)
	}
	for _, imgs := range perPage {
		best, ok := largestImage(imgs)
		if !ok {
			continue
		}
		raw, err := io.ReadAll(best)
		if err != nil {
			continue
		}
		out, mime, err := pageImage(raw, best.FileType, best.Width, best.Height)
		if err != nil {
			continue
		}
		pages = append(pages, ScanPage{Page: best.PageNr, Data: out, MIME: mime})
	}
	if len(pages) == 0 {
		return nil, total, fmt.Errorf("auf den Seiten %d–%d wurden keine lesbaren Bilder gefunden", from, to)
	}
	return pages, total, nil
}

// largestImage nimmt pro Seite das größte Bild, das ist beim Scan die Seite selbst.
func largestImage(imgs map[int]model.Image) (model.Image, bool) {
	var best model.Image
	found := false
	for _, img := range imgs {
		if img.Thumb || img.IsImgMask {
			continue
		}
		if !found || img.Width*img.Height > best.Width*best.Height {
			best, found = img, true
		}
	}
	return best, found
}

// pageImage gibt JPEG/PNG unverändert weiter, wenn klein genug; sonst (und bei TIFF) wird
// auf scanMaxSide verkleinert und als JPEG neu kodiert.
func pageImage(raw []byte, fileType string, w, h int) ([]byte, string, error) {
	small := max(w, h) <= scanMaxSide && len(raw) <= maxImageBytes
	switch {
	case fileType == "jpg" && small:
		return raw, "image/jpeg", nil
	case fileType == "png" && small:
		return raw, "image/png", nil
	case fileType != "jpg" && fileType != "png" && fileType != "tif":
		return nil, "", fmt.Errorf("Bildformat %q wird nicht unterstützt", fileType)
	}

	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, "", err
	}
	b := src.Bounds()
	scale := min(1.0, float64(scanMaxSide)/float64(max(b.Dx(), b.Dy())))
	dst := image.NewRGBA(image.Rect(0, 0, max(1, int(float64(b.Dx())*scale)), max(1, int(float64(b.Dy())*scale))))
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, b, draw.Src, nil)

	var buf bytes.Buffer
	for _, q := range []int{85, 70, 55} {
		buf.Reset()
		if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: q}); err != nil {
			return nil, "", err
		}
		if buf.Len() <= maxImageBytes {
			return buf.Bytes(), "image/jpeg", nil
		}
	}
	return nil, "", errors.New("Seitenbild bleibt zu groß")
}
