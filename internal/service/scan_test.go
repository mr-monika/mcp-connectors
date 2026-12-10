package service

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
)

// scanPDF baut ein PDF wie aus einem Scanner: eine JPEG-Seite pro Bild, keine Textebene.
func scanPDF(t *testing.T, pages int, w, h int) []byte {
	t.Helper()
	var imgs []io.Reader
	for p := 0; p < pages; p++ {
		img := image.NewGray(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				img.SetGray(x, y, color.Gray{Y: uint8((x*7 + y*13 + p*50) % 256)})
			}
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
			t.Fatal(err)
		}
		imgs = append(imgs, bytes.NewReader(buf.Bytes()))
	}
	var out bytes.Buffer
	if err := api.ImportImages(context.Background(), nil, &out, imgs, pdfcpu.DefaultImportConfig(), model.NewStatelessConfiguration()); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestScanPages(t *testing.T) {
	ctx := context.Background()
	data := scanPDF(t, 6, 600, 800)

	if _, err := ExtractContent("scan.pdf", "application/pdf", data); !errors.Is(err, ErrScannedPDF) {
		t.Fatalf("erwartet ErrScannedPDF, bekommen %v", err)
	}

	pages, total, err := ScanPages(ctx, data, 1)
	if err != nil {
		t.Fatal(err)
	}
	if total != 6 || len(pages) != ScanPagesPerCall || pages[0].Page != 1 || pages[0].MIME != "image/jpeg" {
		t.Fatalf("total=%d pages=%d first=%+v", total, len(pages), pages[0].Page)
	}

	pages, _, err = ScanPages(ctx, data, 5)
	if err != nil || len(pages) != 2 || pages[1].Page != 6 {
		t.Fatalf("Seiten 5-6: %v %d", err, len(pages))
	}

	if _, _, err := ScanPages(ctx, data, 7); err == nil {
		t.Fatal("Seite 7 darf es nicht geben")
	}
}

func TestScanPagesDownscale(t *testing.T) {
	data := scanPDF(t, 1, 2600, 3600)
	pages, _, err := ScanPages(context.Background(), data, 1)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(pages[0].Data))
	if err != nil {
		t.Fatal(err)
	}
	if max(cfg.Width, cfg.Height) > scanMaxSide || len(pages[0].Data) > maxImageBytes {
		t.Fatalf("nicht verkleinert: %dx%d, %d Bytes", cfg.Width, cfg.Height, len(pages[0].Data))
	}
}
