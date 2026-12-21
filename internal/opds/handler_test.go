package opds

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"comic-opds/internal/archive"
	"comic-opds/internal/auth"
	"comic-opds/internal/cache"
	"comic-opds/internal/config"
	"comic-opds/internal/library"
)

func createTestCBZ(t *testing.T, path string, pages int) [][]byte {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	out := make([][]byte, pages)
	for i := 0; i < pages; i++ {
		img := image.NewRGBA(image.Rect(0, 0, 640, 900))
		c := color.RGBA{R: uint8(30 * (i + 1)), G: 80, B: 140, A: 255}
		for y := 0; y < 900; y += 10 {
			for x := 0; x < 640; x += 10 {
				img.Set(x, y, c)
			}
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
			t.Fatal(err)
		}
		out[i] = buf.Bytes()
		w, err := zw.Create(filepath.Join("pages", string(rune('1'+i))+".jpg"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(out[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestOPDSFlowAndPSEStreaming(t *testing.T) {
	tmp := t.TempDir()
	comicsDir := filepath.Join(tmp, "comics")
	if err := os.MkdirAll(comicsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pageBytes := createTestCBZ(t, filepath.Join(comicsDir, "Saga 01.cbz"), 3)

	hash, err := auth.HashPassword("secret123")
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.OPDS.AuthEnabled = true
	cfg.OPDS.Username = "reader"
	cfg.OPDS.PasswordHash = hash
	cfg.Cache.Dir = filepath.Join(tmp, "cache")
	cfg.Roots = []config.Root{{Name: "Library", Path: comicsDir}}

	mgr := config.NewManager(filepath.Join(tmp, "config.toml"), cfg)
	scratch, err := archive.NewScratchCache(filepath.Join(cfg.Cache.Dir, "scratch"), 64*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	engine := archive.NewEngine(scratch, 4)
	defer engine.Close()
	meta := cache.NewMetadataCache(filepath.Join(cfg.Cache.Dir, "meta.json"), 100, false)
	defer meta.Close()
	thumbs, err := cache.NewThumbnailCache(filepath.Join(cfg.Cache.Dir, "thumbs"), 320, 80, 64*1024*1024, engine)
	if err != nil {
		t.Fatal(err)
	}
	authCache := auth.NewBasicAuthCache(5 * time.Minute)

	mux := http.NewServeMux()
	NewHandler(mgr, authCache, engine, meta, thumbs).Routes(mux, true)

	// 1. Unauthorized without Basic Auth.
	req := httptest.NewRequest(http.MethodGet, "/opds", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", rec.Code)
	}

	// 2. Root feed with Basic Auth (both / and /opds return 200 OK directly without redirect).
	for _, rootPath := range []string{"/", "/opds"} {
		req = httptest.NewRequest(http.MethodGet, rootPath, nil)
		req.SetBasicAuth("reader", "secret123")
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, body = %s", rootPath, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if !strings.Contains(body, `xmlns:pse="http://vaemendis.net/opds-pse/ns"`) {
			t.Fatalf("missing OPDS-PSE namespace in %s feed:\n%s", rootPath, body)
		}
	}

	// 3. Browse Library folder and verify OPDS-PSE link + pse:count="3".
	rootID := library.EncodeID("Library", "")
	req = httptest.NewRequest(http.MethodGet, "/opds/browse/"+rootID, nil)
	req.SetBasicAuth("reader", "secret123")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /opds/browse status = %d", rec.Code)
	}
	browseXML := rec.Body.String()
	if !strings.Contains(browseXML, `pse:count="3"`) {
		t.Fatalf("expected pse:count=\"3\" in feed:\n%s", browseXML)
	}
	if !strings.Contains(browseXML, `{pageNumber}?zero_based=true`) {
		t.Fatalf("expected zero_based pageNumber template in feed:\n%s", browseXML)
	}

	// Ensure XML parses cleanly.
	var parsed Feed
	if err := xml.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid XML feed: %v", err)
	}
	if len(parsed.Entries) != 1 {
		t.Fatalf("expected 1 comic entry, got %d", len(parsed.Entries))
	}

	// 4. Stream page 1 (0-based) and verify exact pass-through bytes + ETag 304.
	comicID := library.EncodeID("Library", "Saga 01.cbz")
	req = httptest.NewRequest(http.MethodGet, "/opds/stream/"+comicID+"/1?zero_based=true", nil)
	req.SetBasicAuth("reader", "secret123")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("stream page 1 status = %d", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), pageBytes[1]) {
		t.Fatalf("streamed page 1 bytes differ from original")
	}
	if gotCC := rec.Header().Get("Cache-Control"); gotCC != "no-store" {
		t.Fatalf("expected Cache-Control: no-store on streamed page, got %q", gotCC)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatalf("expected ETag header on streamed page")
	}

	req = httptest.NewRequest(http.MethodGet, "/opds/stream/"+comicID+"/1?zero_based=true", nil)
	req.SetBasicAuth("reader", "secret123")
	req.Header.Set("If-None-Match", etag)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified, got %d", rec.Code)
	}

	// 5. Thumbnail generation & caching.
	req = httptest.NewRequest(http.MethodGet, "/opds/thumb/"+comicID, nil)
	req.SetBasicAuth("reader", "secret123")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("thumb status = %d", rec.Code)
	}
	img, _, err := image.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("decode thumb: %v", err)
	}
	if img.Bounds().Dx() != 320 {
		t.Fatalf("expected resized thumb width 320, got %d", img.Bounds().Dx())
	}
}
