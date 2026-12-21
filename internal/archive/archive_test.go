package archive

import (
	"archive/zip"
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestNaturalLess(t *testing.T) {
	cases := [][2]string{
		{"page2.jpg", "page10.jpg"},
		{"01.jpg", "02.jpg"},
		{"Vol 1/p2.png", "Vol 1/p10.png"},
		{"cover.jpg", "page1.jpg"},
		{"a01.jpg", "a001.jpg"},
	}
	for _, tc := range cases {
		if !NaturalLess(tc[0], tc[1]) {
			t.Errorf("expected NaturalLess(%q, %q) == true", tc[0], tc[1])
		}
		if NaturalLess(tc[1], tc[0]) {
			t.Errorf("expected NaturalLess(%q, %q) == false", tc[1], tc[0])
		}
	}
}

func makeJPEGBytes(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func makePNGBytes(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func writeTestZIP(t *testing.T, dst string, entries map[string][]byte) {
	t.Helper()
	f, err := os.Create(dst)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	defer f.Close()

	zw := zip.NewWriter(f)
	for name, data := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip entry %s: %v", name, err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatalf("write zip entry %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
}

func TestInspectAndStreamMagicBytesZIPNamedCBR(t *testing.T) {
	dir := t.TempDir()
	// Intentionally name a ZIP archive ".cbr" to verify magic-bytes detection.
	comicPath := filepath.Join(dir, "Issue 1.cbr")

	p1 := makeJPEGBytes(t, 400, 600, color.RGBA{R: 200, G: 10, B: 10, A: 255})
	p2 := makePNGBytes(t, 400, 600, color.RGBA{R: 10, G: 200, B: 10, A: 255})
	p10 := makeJPEGBytes(t, 400, 600, color.RGBA{R: 10, G: 10, B: 200, A: 255})

	writeTestZIP(t, comicPath, map[string][]byte{
		"page10.jpg":          p10,
		"page1.jpg":           p1,
		"page2.png":           p2,
		"__MACOSX/._page1.jpg": []byte("junk"),
		"Thumbs.db":           []byte("junk"),
		"ComicInfo.xml":       []byte("<ComicInfo/>"),
	})

	info, err := Inspect(comicPath)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if info.Format != FormatZIP {
		t.Fatalf("expected FormatZIP via magic bytes, got %s", info.Format)
	}
	if len(info.Pages) != 3 {
		t.Fatalf("expected 3 image pages, got %d: %+v", len(info.Pages), info.Pages)
	}
	wantNames := []string{"page1.jpg", "page2.png", "page10.jpg"}
	for i, want := range wantNames {
		if info.Pages[i].Name != want {
			t.Fatalf("page[%d] = %q, want %q", i, info.Pages[i].Name, want)
		}
	}

	scratch, err := NewScratchCache(filepath.Join(dir, "scratch"), 64*1024*1024)
	if err != nil {
		t.Fatalf("NewScratchCache: %v", err)
	}
	engine := NewEngine(scratch, 2)
	defer engine.Close()

	// Verify concurrent streaming returns exact pass-through bytes.
	expectedBytes := [][]byte{p1, p2, p10}
	expectedMimes := []string{"image/jpeg", "image/png", "image/jpeg"}

	var wg sync.WaitGroup
	for round := 0; round < 4; round++ {
		for idx := 0; idx < 3; idx++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				rc, mime, size, err := engine.OpenPage(context.Background(), comicPath, info, i)
				if err != nil {
					t.Errorf("OpenPage(%d): %v", i, err)
					return
				}
				defer rc.Close()
				got, err := io.ReadAll(rc)
				if err != nil {
					t.Errorf("ReadAll(%d): %v", i, err)
					return
				}
				if mime != expectedMimes[i] {
					t.Errorf("page %d mime = %q, want %q", i, mime, expectedMimes[i])
				}
				if size != int64(len(expectedBytes[i])) {
					t.Errorf("page %d size = %d, want %d", i, size, len(expectedBytes[i]))
				}
				if !bytes.Equal(got, expectedBytes[i]) {
					t.Errorf("page %d bytes mismatch", i)
				}
			}(idx)
		}
	}
	wg.Wait()
}

func TestOptimizeCBZWithMaxWidthAndBackup(t *testing.T) {
	dir := t.TempDir()
	comicPath := filepath.Join(dir, "Giant.cbz")

	p1 := makeJPEGBytes(t, 2400, 3200, color.RGBA{R: 180, G: 40, B: 40, A: 255})
	p2 := makeJPEGBytes(t, 1200, 1600, color.RGBA{R: 40, G: 180, B: 40, A: 255})

	writeTestZIP(t, comicPath, map[string][]byte{
		"01.jpg": p1,
		"02.jpg": p2,
	})

	res, err := ConvertToCBZ(comicPath, ConvertOptions{
		BackupDir:  "bk",
		IncludeZIP: true,
		MaxWidth:   1600,
		Quality:    80,
	})
	if err != nil {
		t.Fatalf("ConvertToCBZ failed: %v", err)
	}
	if res.Skipped {
		t.Fatalf("expected optimization to run, skipped: %s", res.SkipReason)
	}
	if res.Pages != 2 || res.ResizedPages != 1 {
		t.Fatalf("expected 2 pages / 1 resized, got pages=%d resized=%d", res.Pages, res.ResizedPages)
	}
	if res.BackupPath != filepath.Join(dir, "bk", "Giant.cbz") {
		t.Fatalf("unexpected backup path: %s", res.BackupPath)
	}
	if _, err := os.Stat(res.BackupPath); err != nil {
		t.Fatalf("backup file missing: %v", err)
	}

	// Re-running optimize must skip since all pages are now <= 1600px.
	res2, err := ConvertToCBZ(comicPath, ConvertOptions{
		BackupDir:  "bk",
		IncludeZIP: true,
		MaxWidth:   1600,
		Quality:    80,
	})
	if err != nil {
		t.Fatalf("second ConvertToCBZ failed: %v", err)
	}
	if !res2.Skipped {
		t.Fatalf("expected second pass to be skipped as already optimized")
	}
}
