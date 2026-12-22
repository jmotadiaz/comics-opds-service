package admin

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"comic-opds/internal/archive"
	"comic-opds/internal/auth"
	"comic-opds/internal/cache"
	"comic-opds/internal/config"
	"comic-opds/internal/library"
)

//go:embed templates/*.html
var templateFS embed.FS

// Handler serves the minimal embedded Admin Web UI.
type Handler struct {
	cfgMgr    *config.Manager
	sessions  *auth.SessionManager
	authCache *auth.BasicAuthCache
	meta      *cache.MetadataCache
	thumbs    *cache.ThumbnailCache
	scratch   *archive.ScratchCache
	optimizer *Optimizer
	startedAt time.Time

	loginTmpl     *template.Template
	dashboardTmpl *template.Template
}

// NewHandler constructs the Admin UI handler with embedded HTML templates.
func NewHandler(
	cfgMgr *config.Manager,
	sessions *auth.SessionManager,
	authCache *auth.BasicAuthCache,
	meta *cache.MetadataCache,
	thumbs *cache.ThumbnailCache,
	scratch *archive.ScratchCache,
) (*Handler, error) {
	loginTmpl, err := template.ParseFS(templateFS, "templates/layout.html", "templates/login.html")
	if err != nil {
		return nil, fmt.Errorf("parse login template: %w", err)
	}
	dashboardTmpl, err := template.ParseFS(templateFS, "templates/layout.html", "templates/dashboard.html")
	if err != nil {
		return nil, fmt.Errorf("parse dashboard template: %w", err)
	}
	return &Handler{
		cfgMgr:        cfgMgr,
		sessions:      sessions,
		authCache:     authCache,
		meta:          meta,
		thumbs:        thumbs,
		scratch:       scratch,
		optimizer:     NewOptimizer(),
		startedAt:     time.Now(),
		loginTmpl:     loginTmpl,
		dashboardTmpl: dashboardTmpl,
	}, nil
}

// Close cancels any running background optimization job cleanly.
func (h *Handler) Close() {
	if h.optimizer != nil {
		h.optimizer.Close()
	}
}

// Routes registers all admin endpoints on mux.
func (h *Handler) Routes(mux *http.ServeMux, mountRootRedirect bool) {
	if mountRootRedirect {
		mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/admin", http.StatusFound)
		})
	}
	mux.HandleFunc("GET /admin/login", h.handleLoginGet)
	mux.HandleFunc("POST /admin/login", h.handleLoginPost)
	mux.HandleFunc("POST /admin/logout", h.handleLogout)

	protect := h.requireAdmin
	mux.Handle("GET /admin", protect(http.HandlerFunc(h.handleDashboard)))
	mux.Handle("GET /admin/{$}", protect(http.HandlerFunc(h.handleDashboard)))
	mux.Handle("GET /admin/optimize/browse", protect(http.HandlerFunc(h.handleOptimizeBrowse)))
	mux.Handle("POST /admin/optimize/start", protect(http.HandlerFunc(h.handleOptimizeStart)))
	mux.Handle("POST /admin/optimize/cancel", protect(http.HandlerFunc(h.handleOptimizeCancel)))
	mux.Handle("GET /admin/optimize/status", protect(http.HandlerFunc(h.handleOptimizeStatus)))
	mux.Handle("POST /admin/opds", protect(http.HandlerFunc(h.handleOPDSUpdate)))
	mux.Handle("POST /admin/cache/config", protect(http.HandlerFunc(h.handleCacheConfig)))
	mux.Handle("POST /admin/cache/purge", protect(http.HandlerFunc(h.handleCachePurge)))
	mux.Handle("POST /admin/password", protect(http.HandlerFunc(h.handlePasswordChange)))
}

func (h *Handler) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := h.cfgMgr.Get()
		if cfg.Admin.PasswordHash == "" {
			h.renderLogin(w, http.StatusServiceUnavailable, cfg, "")
			return
		}
		if _, ok := h.sessions.ValidateRequest(r, cfg.Admin.Username); !ok {
			http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) handleLoginGet(w http.ResponseWriter, r *http.Request) {
	cfg := h.cfgMgr.Get()
	if cfg.Admin.PasswordHash == "" {
		h.renderLogin(w, http.StatusServiceUnavailable, cfg, "")
		return
	}
	if _, ok := h.sessions.ValidateRequest(r, cfg.Admin.Username); ok {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
		return
	}
	h.renderLogin(w, http.StatusOK, cfg, "")
}

func (h *Handler) handleLoginPost(w http.ResponseWriter, r *http.Request) {
	cfg := h.cfgMgr.Get()
	if cfg.Admin.PasswordHash == "" {
		h.renderLogin(w, http.StatusServiceUnavailable, cfg, "")
		return
	}
	if err := r.ParseForm(); err != nil {
		h.renderLogin(w, http.StatusBadRequest, cfg, "Formulario inválido")
		return
	}
	user := strings.TrimSpace(r.FormValue("username"))
	pass := r.FormValue("password")

	if user != cfg.Admin.Username || !auth.VerifyPassword(cfg.Admin.PasswordHash, pass) {
		h.renderLogin(w, http.StatusUnauthorized, cfg, "Credenciales incorrectas")
		return
	}
	h.sessions.SetSession(w, r, cfg.Admin.Username)
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	h.sessions.ClearSession(w, r)
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}

type rootView struct {
	Name     string
	Path     string
	OK       bool
	Writable bool
	Status   string
}

func (h *Handler) handleDashboard(w http.ResponseWriter, r *http.Request) {
	cfg := h.cfgMgr.Get()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	roots := make([]rootView, 0, len(cfg.Roots))
	for _, rt := range cfg.Roots {
		rv := rootView{Name: rt.Name, Path: rt.Path}
		st, err := os.Stat(rt.Path)
		switch {
		case err != nil:
			rv.Status = "No accesible"
		case !st.IsDir():
			rv.Status = "No es carpeta"
		default:
			rv.OK = true
			rv.Status = "OK"
			if CheckWritableDir(rt.Path) == nil {
				rv.Writable = true
			}
		}
		roots = append(roots, rv)
	}

	thumbStats := h.thumbs.Stats()
	scratchStats := h.scratch.Stats()
	metaStats := h.meta.Stats()
	optStatus := h.optimizer.Status()

	data := map[string]any{
		"PageTitle":       "Panel",
		"Config":          cfg,
		"ConfigPath":      h.cfgMgr.Path(),
		"AdminUser":       cfg.Admin.Username,
		"HasOPDSPassword": cfg.OPDS.PasswordHash != "",
		"Roots":           roots,
		"OptStatus":       optStatus,
		"MemAllocMB":      fmt.Sprintf("%.1f", float64(ms.Alloc)/(1024*1024)),
		"MemSysMB":        fmt.Sprintf("%.1f", float64(ms.Sys)/(1024*1024)),
		"Uptime":          time.Since(h.startedAt).Round(time.Second).String(),
		"MetaStats":       metaStats,
		"ThumbStats":      thumbStats,
		"ThumbSizeMB":     fmt.Sprintf("%.1f", float64(thumbStats.SizeBytes)/(1024*1024)),
		"ThumbMaxMB":      fmt.Sprintf("%.0f", float64(thumbStats.MaxBytes)/(1024*1024)),
		"ScratchStats":    scratchStats,
		"ScratchSizeMB":   fmt.Sprintf("%.1f", float64(scratchStats.SizeBytes)/(1024*1024)),
		"ScratchMaxMB":    fmt.Sprintf("%.0f", float64(scratchStats.MaxBytes)/(1024*1024)),
		"FlashOK":         r.URL.Query().Get("ok"),
		"FlashErr":        r.URL.Query().Get("err"),
	}
	h.renderTemplate(w, http.StatusOK, h.dashboardTmpl, data)
}

func (h *Handler) handleOptimizeStart(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		redirectFlash(w, r, "", "Formulario inválido")
		return
	}
	rootName := strings.TrimSpace(r.FormValue("root"))
	subPath := strings.TrimSpace(r.FormValue("subpath"))
	subPath = strings.TrimPrefix(subPath, "/")
	maxWidth, _ := strconv.Atoi(r.FormValue("max_width"))
	quality, _ := strconv.Atoi(r.FormValue("quality"))
	backupDir := strings.TrimSpace(r.FormValue("backup_dir"))
	dryRun := r.FormValue("dry_run") == "on"
	deleteOrig := r.FormValue("delete_original") == "on"

	if maxWidth < 0 || maxWidth > 4000 {
		redirectFlash(w, r, "", "Ancho máximo fuera de rango (0–4000)")
		return
	}
	if quality < 40 || quality > 95 {
		quality = 82
	}
	if strings.ContainsAny(backupDir, "/\\") || backupDir == ".." {
		redirectFlash(w, r, "", "Nombre de carpeta de respaldo inválido")
		return
	}

	cfg := h.cfgMgr.Get()
	// Validate target strictly inside configured catalog roots (blocks path traversal).
	id := library.EncodeID(rootName, subPath)
	if strings.Contains(subPath, "..") {
		redirectFlash(w, r, "", "Subruta inválida")
		return
	}
	rp, err := library.Resolve(cfg.Roots, id)
	if err != nil {
		redirectFlash(w, r, "", "Ruta no encontrada dentro del catálogo: "+err.Error())
		return
	}

	display := rootName
	if rp.RelPath != "" {
		display = rootName + "/" + rp.RelPath
	}

	err = h.optimizer.Start(OptimizeRequest{
		TargetPath:     rp.FullPath,
		DisplayTarget:  display,
		MaxWidth:       maxWidth,
		Quality:        quality,
		BackupDir:      backupDir,
		DryRun:         dryRun,
		DeleteOriginal: deleteOrig,
	})
	if err != nil {
		redirectFlash(w, r, "", err.Error())
		return
	}
	if dryRun {
		redirectFlash(w, r, "Simulación iniciada sobre "+display, "")
	} else {
		redirectFlash(w, r, "Optimización iniciada (1 worker) sobre "+display, "")
	}
}

func (h *Handler) handleOptimizeCancel(w http.ResponseWriter, r *http.Request) {
	if h.optimizer.Cancel() {
		redirectFlash(w, r, "Cancelación solicitada", "")
		return
	}
	redirectFlash(w, r, "", "No hay ninguna optimización en curso")
}

func (h *Handler) handleOptimizeStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(h.optimizer.Status())
}

type browseItem struct {
	Name    string `json:"name"`
	Subpath string `json:"subpath"`
	SizeMB  string `json:"size_mb,omitempty"`
}

type browseResponse struct {
	Root    string       `json:"root"`
	Subpath string       `json:"subpath"`
	Parent  string       `json:"parent"`
	HasUp   bool         `json:"has_up"`
	Folders []browseItem `json:"folders"`
	Comics  []browseItem `json:"comics"`
}

func (h *Handler) handleOptimizeBrowse(w http.ResponseWriter, r *http.Request) {
	rootName := strings.TrimSpace(r.URL.Query().Get("root"))
	subPath := strings.TrimPrefix(strings.TrimSpace(r.URL.Query().Get("subpath")), "/")
	if strings.Contains(subPath, "..") {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	cfg := h.cfgMgr.Get()
	rp, err := library.Resolve(cfg.Roots, library.EncodeID(rootName, subPath))
	if err != nil {
		http.Error(w, "path not found", http.StatusNotFound)
		return
	}
	if !rp.Info.IsDir() {
		http.Error(w, "not a directory", http.StatusBadRequest)
		return
	}

	folders, comics, err := library.ListDir(rp)
	if err != nil {
		http.Error(w, "failed to read directory", http.StatusInternalServerError)
		return
	}

	resp := browseResponse{
		Root:    rp.RootName,
		Subpath: rp.RelPath,
		HasUp:   rp.RelPath != "",
		Folders: make([]browseItem, 0, len(folders)),
		Comics:  make([]browseItem, 0, len(comics)),
	}
	if rp.RelPath != "" {
		if idx := strings.LastIndex(rp.RelPath, "/"); idx >= 0 {
			resp.Parent = rp.RelPath[:idx]
		}
	}

	for _, f := range folders {
		if f.Name == "bk" {
			continue
		}
		childSub := f.Name
		if rp.RelPath != "" {
			childSub = rp.RelPath + "/" + f.Name
		}
		resp.Folders = append(resp.Folders, browseItem{
			Name:    f.Name,
			Subpath: childSub,
		})
	}
	for _, c := range comics {
		childSub := c.Name
		if rp.RelPath != "" {
			childSub = rp.RelPath + "/" + c.Name
		}
		resp.Comics = append(resp.Comics, browseItem{
			Name:    c.Name,
			Subpath: childSub,
			SizeMB:  fmt.Sprintf("%.1f MB", float64(c.Size)/(1024*1024)),
		})
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}

func (h *Handler) handleOPDSUpdate(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		redirectFlash(w, r, "", "Formulario inválido")
		return
	}
	title := strings.TrimSpace(r.FormValue("title"))
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	authEnabled := r.FormValue("auth_enabled") == "on"
	pageSize, _ := strconv.Atoi(r.FormValue("page_size"))

	var newHash string
	if password != "" {
		var err error
		newHash, err = auth.HashPassword(password)
		if err != nil {
			redirectFlash(w, r, "", "Error al hashear contraseña: "+err.Error())
			return
		}
	}

	err := h.cfgMgr.Update(func(c *config.Config) error {
		if title != "" {
			c.OPDS.Title = title
		}
		if pageSize > 0 {
			c.OPDS.PageSize = pageSize
		}
		c.OPDS.AuthEnabled = authEnabled
		if username != "" {
			c.OPDS.Username = username
		}
		if newHash != "" {
			c.OPDS.PasswordHash = newHash
		}
		return nil
	})
	if err != nil {
		redirectFlash(w, r, "", err.Error())
		return
	}
	h.authCache.Invalidate()
	redirectFlash(w, r, "Configuración OPDS guardada", "")
}

func (h *Handler) handleCacheConfig(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		redirectFlash(w, r, "", "Formulario inválido")
		return
	}
	thumbWidth, _ := strconv.Atoi(r.FormValue("thumb_width"))
	thumbQuality, _ := strconv.Atoi(r.FormValue("thumb_quality"))
	maxThumbMB, _ := strconv.ParseInt(r.FormValue("max_thumb_mb"), 10, 64)
	maxScratchMB, _ := strconv.ParseInt(r.FormValue("max_scratch_mb"), 10, 64)
	persistMeta := r.FormValue("persist_metadata") == "on"

	err := h.cfgMgr.Update(func(c *config.Config) error {
		if thumbWidth >= 120 && thumbWidth <= 1200 {
			c.Cache.ThumbWidth = thumbWidth
		}
		if thumbQuality >= 40 && thumbQuality <= 95 {
			c.Cache.ThumbQuality = thumbQuality
		}
		if maxThumbMB >= 16 {
			c.Cache.MaxThumbMB = maxThumbMB
		}
		if maxScratchMB >= 64 {
			c.Cache.MaxScratchMB = maxScratchMB
		}
		c.Cache.PersistMetadata = persistMeta
		return nil
	})
	if err != nil {
		redirectFlash(w, r, "", err.Error())
		return
	}
	redirectFlash(w, r, "Límites de caché actualizados", "")
}

func (h *Handler) handleCachePurge(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		redirectFlash(w, r, "", "Formulario inválido")
		return
	}
	target := r.FormValue("target")
	switch target {
	case "thumbs":
		_ = h.thumbs.Purge()
		redirectFlash(w, r, "Caché de miniaturas limpiada", "")
	case "scratch":
		_ = h.scratch.Purge()
		redirectFlash(w, r, "Caché scratch de CBR sólidos limpiada", "")
	case "meta":
		_ = h.meta.Purge()
		redirectFlash(w, r, "Caché de metadatos limpiada", "")
	case "all":
		_ = h.thumbs.Purge()
		_ = h.scratch.Purge()
		_ = h.meta.Purge()
		redirectFlash(w, r, "Todas las cachés limpiadas", "")
	default:
		redirectFlash(w, r, "", "Objetivo de limpieza no válido")
	}
}

func (h *Handler) handlePasswordChange(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		redirectFlash(w, r, "", "Formulario inválido")
		return
	}
	current := r.FormValue("current_password")
	next := r.FormValue("new_password")
	if len(next) < 6 {
		redirectFlash(w, r, "", "La nueva contraseña debe tener al menos 6 caracteres")
		return
	}

	cfg := h.cfgMgr.Get()
	if !auth.VerifyPassword(cfg.Admin.PasswordHash, current) {
		redirectFlash(w, r, "", "La contraseña actual no coincide")
		return
	}
	hash, err := auth.HashPassword(next)
	if err != nil {
		redirectFlash(w, r, "", err.Error())
		return
	}
	if err := h.cfgMgr.Update(func(c *config.Config) error {
		c.Admin.PasswordHash = hash
		return nil
	}); err != nil {
		redirectFlash(w, r, "", err.Error())
		return
	}
	h.sessions.InvalidateAll()
	h.sessions.SetSession(w, r, cfg.Admin.Username)
	redirectFlash(w, r, "Contraseña de administrador actualizada", "")
}

func (h *Handler) renderLogin(w http.ResponseWriter, status int, cfg config.Config, errMsg string) {
	data := map[string]any{
		"PageTitle":   "Login",
		"Disabled":    cfg.Admin.PasswordHash == "",
		"DefaultUser": cfg.Admin.Username,
		"ConfigPath":  h.cfgMgr.Path(),
		"Error":       errMsg,
	}
	h.renderTemplate(w, status, h.loginTmpl, data)
}

func (h *Handler) renderTemplate(w http.ResponseWriter, status int, tmpl *template.Template, data any) {
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "layout", data); err != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func redirectFlash(w http.ResponseWriter, r *http.Request, okMsg, errMsg string) {
	q := url.Values{}
	if okMsg != "" {
		q.Set("ok", okMsg)
	}
	if errMsg != "" {
		q.Set("err", errMsg)
	}
	target := "/admin"
	if encoded := q.Encode(); encoded != "" {
		target += "?" + encoded
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}
