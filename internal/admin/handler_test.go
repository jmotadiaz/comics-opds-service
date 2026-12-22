package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"comic-opds/internal/archive"
	"comic-opds/internal/auth"
	"comic-opds/internal/cache"
	"comic-opds/internal/config"
)

func TestAdminDisabledWithoutPasswordAndOptimizeFlow(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.toml")
	comicsDir := filepath.Join(tmp, "comics")
	if err := os.MkdirAll(comicsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Cache.Dir = filepath.Join(tmp, "cache")
	cfg.Roots = []config.Root{{Name: "Marvel", Path: comicsDir}}
	mgr := config.NewManager(cfgPath, cfg)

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

	sessions := auth.NewSessionManager("test_admin", time.Hour)
	authCache := auth.NewBasicAuthCache(time.Minute)
	h, err := NewHandler(mgr, sessions, authCache, meta, thumbs, scratch)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	mux := http.NewServeMux()
	h.Routes(mux, true)

	// 1. Without admin password set, /admin returns 503.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when admin password unset, got %d", rec.Code)
	}

	// 2. Set admin password in config.
	hash, err := auth.HashPassword("adminpass")
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Update(func(c *config.Config) error {
		c.Admin.PasswordHash = hash
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	st, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("expected config mode 0600, got %o", st.Mode().Perm())
	}

	// 3. Login via POST /admin/login.
	form := url.Values{"username": {"admin"}, "password": {"adminpass"}}
	req := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect on login, got %d", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatalf("expected session cookie after login")
	}

	// 4. Render dashboard with session cookie and verify aligned root + RW badge.
	req = httptest.NewRequest(http.MethodGet, "/admin", nil)
	req.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Marvel") || !strings.Contains(rec.Body.String(), "Lectura / Escritura") {
		t.Fatalf("dashboard failed: status=%d", rec.Code)
	}

	// 4b. Browse catalog folder via /admin/optimize/browse (excludes bk/ and blocks traversal).
	if err := os.MkdirAll(filepath.Join(comicsDir, "X-Men"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(comicsDir, "bk"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(comicsDir, "Issue 1.cbr"), []byte("dummy"), 0o644); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, "/admin/optimize/browse?root=Marvel", nil)
	req.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("browse failed: status=%d", rec.Code)
	}
	var br browseResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &br); err != nil {
		t.Fatalf("decode browse: %v", err)
	}
	if len(br.Folders) != 1 || br.Folders[0].Name != "X-Men" || len(br.Comics) != 1 || br.Comics[0].Name != "Issue 1.cbr" {
		t.Fatalf("unexpected browse response: %+v", br)
	}
	req = httptest.NewRequest(http.MethodGet, "/admin/optimize/browse?root=Marvel&subpath=../etc", nil)
	req.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on browse traversal, got %d", rec.Code)
	}

	// 5. Reject path traversal in optimizer subpath.
	badForm := url.Values{"root": {"Marvel"}, "subpath": {"../etc"}, "max_width": {"2000"}, "quality": {"82"}}
	req = httptest.NewRequest(http.MethodPost, "/admin/optimize/start", strings.NewReader(badForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if !strings.Contains(rec.Header().Get("Location"), "err=") {
		t.Fatalf("expected error flash on traversal subpath, got %q", rec.Header().Get("Location"))
	}

	// 6. Start a dry-run optimize job on Marvel and poll until done.
	optForm := url.Values{
		"root":       {"Marvel"},
		"max_width":  {"2000"},
		"quality":    {"82"},
		"backup_dir": {"bk"},
		"dry_run":    {"on"},
	}
	req = httptest.NewRequest(http.MethodPost, "/admin/optimize/start", strings.NewReader(optForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "ok=") {
		t.Fatalf("optimize start failed: status=%d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	deadline := time.Now().Add(3 * time.Second)
	var status OptimizeStatus
	for time.Now().Before(deadline) {
		req = httptest.NewRequest(http.MethodGet, "/admin/optimize/status", nil)
		req.AddCookie(cookies[0])
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
			t.Fatalf("decode status: %v", err)
		}
		if status.State == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if status.State != "done" {
		t.Fatalf("expected optimizer state=done, got %+v", status)
	}
}
