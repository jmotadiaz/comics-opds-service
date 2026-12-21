package admin

import (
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

func TestAdminDisabledWithoutPasswordAndLoginFlow(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.toml")
	comicsDir := filepath.Join(tmp, "comics")
	if err := os.MkdirAll(comicsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Cache.Dir = filepath.Join(tmp, "cache")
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

	// Verify config file has strict 0600 permissions.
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

	// 4. Add a comic root using session cookie.
	addForm := url.Values{"name": {"Marvel"}, "path": {comicsDir}}
	req = httptest.NewRequest(http.MethodPost, "/admin/roots/add", strings.NewReader(addForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 after root add, got %d", rec.Code)
	}

	gotCfg := mgr.Get()
	if len(gotCfg.Roots) != 1 || gotCfg.Roots[0].Name != "Marvel" {
		t.Fatalf("root not persisted: %+v", gotCfg.Roots)
	}

	// 5. Render dashboard with session cookie.
	req = httptest.NewRequest(http.MethodGet, "/admin", nil)
	req.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Marvel") {
		t.Fatalf("dashboard failed: status=%d", rec.Code)
	}
}
