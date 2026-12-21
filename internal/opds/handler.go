package opds

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"comic-opds/internal/archive"
	"comic-opds/internal/auth"
	"comic-opds/internal/cache"
	"comic-opds/internal/config"
	"comic-opds/internal/library"
)

// Handler serves OPDS 1.2 + OPDS-PSE v1.1 feeds and streams comic pages.
type Handler struct {
	cfgMgr    *config.Manager
	authCache *auth.BasicAuthCache
	engine    *archive.Engine
	meta      *cache.MetadataCache
	thumbs    *cache.ThumbnailCache
}

// NewHandler creates the OPDS HTTP handler.
func NewHandler(
	cfgMgr *config.Manager,
	authCache *auth.BasicAuthCache,
	engine *archive.Engine,
	meta *cache.MetadataCache,
	thumbs *cache.ThumbnailCache,
) *Handler {
	return &Handler{
		cfgMgr:    cfgMgr,
		authCache: authCache,
		engine:    engine,
		meta:      meta,
		thumbs:    thumbs,
	}
}

// Routes mounts the OPDS endpoints onto mux with optional Basic Auth middleware.
func (h *Handler) Routes(mux *http.ServeMux, mountRoot bool) {
	wrap := h.requireAuth
	if mountRoot {
		// Serve the OPDS root feed directly on "/" too (no 302 redirect, which can strip Basic Auth in iOS clients).
		mux.Handle("GET /{$}", wrap(http.HandlerFunc(h.handleRoot)))
	}
	mux.Handle("GET /opds", wrap(http.HandlerFunc(h.handleRoot)))
	mux.Handle("GET /opds/{$}", wrap(http.HandlerFunc(h.handleRoot)))
	mux.Handle("GET /opds/browse/{id}", wrap(http.HandlerFunc(h.handleBrowse)))
	mux.Handle("GET /opds/thumb/{id}", wrap(http.HandlerFunc(h.handleThumb)))
	mux.Handle("GET /opds/stream/{id}/{page}", wrap(http.HandlerFunc(h.handleStream)))
	mux.Handle("GET /opds/download/{id}", wrap(http.HandlerFunc(h.handleDownload)))
}

func (h *Handler) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := h.cfgMgr.Get()
		if !cfg.OPDS.AuthEnabled {
			next.ServeHTTP(w, r)
			return
		}
		if cfg.OPDS.PasswordHash == "" {
			http.Error(w, "OPDS authentication enabled but no reader password configured", http.StatusServiceUnavailable)
			return
		}
		user, pass, ok := r.BasicAuth()
		if !ok || !h.authCache.Verify(user, pass, cfg.OPDS.Username, cfg.OPDS.PasswordHash) {
			w.Header().Set("WWW-Authenticate", `Basic realm="Comics OPDS", charset="UTF-8"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) handleRoot(w http.ResponseWriter, r *http.Request) {
	cfg := h.cfgMgr.Get()
	now := time.Now().UTC().Format(time.RFC3339)

	feed := newFeed("urn:comic-opds:root", cfg.OPDS.Title, now)
	feed.Links = []Link{
		{Rel: RelSelf, Href: "/opds", Type: MimeNavigation},
		{Rel: RelStart, Href: "/opds", Type: MimeNavigation},
	}

	for _, root := range cfg.Roots {
		id := library.EncodeID(root.Name, "")
		updated := now
		if st, err := os.Stat(root.Path); err == nil {
			updated = st.ModTime().UTC().Format(time.RFC3339)
		}
		feed.Entries = append(feed.Entries, Entry{
			ID:      "urn:comic-opds:" + id,
			Title:   root.Name,
			Updated: updated,
			Links: []Link{
				{
					Rel:  RelSubsection,
					Href: "/opds/browse/" + id,
					Type: MimeAcquisition,
				},
			},
		})
	}

	writeFeed(w, MimeNavigation, feed)
}

func (h *Handler) handleBrowse(w http.ResponseWriter, r *http.Request) {
	cfg := h.cfgMgr.Get()
	id := r.PathValue("id")

	rp, err := library.Resolve(cfg.Roots, id)
	if err != nil {
		writeResolveError(w, err)
		return
	}
	if !rp.Info.IsDir() {
		http.Error(w, "Not a directory", http.StatusBadRequest)
		return
	}

	folders, comics, err := library.ListDir(rp)
	if err != nil {
		http.Error(w, "Failed to read directory", http.StatusInternalServerError)
		return
	}

	page := 1
	if rawPage := r.URL.Query().Get("page"); rawPage != "" {
		if p, err := strconv.Atoi(rawPage); err == nil && p > 0 {
			page = p
		}
	}

	pageSize := cfg.OPDS.PageSize
	all := make([]library.Entry, 0, len(folders)+len(comics))
	all = append(all, folders...)
	all = append(all, comics...)

	total := len(all)
	start := (page - 1) * pageSize
	if start > total {
		start = total
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	slice := all[start:end]

	// Inspect comic headers concurrently for just the current page (bounded worker pool).
	type inspectResult struct {
		info *archive.ArchiveInfo
		err  error
	}
	results := make([]inspectResult, len(slice))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)

	hasComics := false
	for i, item := range slice {
		if item.IsDir {
			continue
		}
		hasComics = true
		wg.Add(1)
		go func(idx int, ent library.Entry) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			info, err := h.meta.GetWithStat(ent.Full, ent.ModTime.UnixNano(), ent.Size)
			results[idx] = inspectResult{info: info, err: err}
		}(i, item)
	}
	wg.Wait()

	title := rp.RootName
	if rp.RelPath != "" {
		title = path.Base(rp.RelPath)
	}

	feedType := MimeNavigation
	if hasComics {
		feedType = MimeAcquisition
	}

	selfHref := fmt.Sprintf("/opds/browse/%s", rp.ID)
	if page > 1 {
		selfHref = fmt.Sprintf("/opds/browse/%s?page=%d", rp.ID, page)
	}

	feed := newFeed("urn:comic-opds:"+rp.ID, title, rp.Info.ModTime().UTC().Format(time.RFC3339))
	feed.Links = []Link{
		{Rel: RelSelf, Href: selfHref, Type: feedType},
		{Rel: RelStart, Href: "/opds", Type: MimeNavigation},
	}
	if page > 1 {
		prevHref := fmt.Sprintf("/opds/browse/%s?page=%d", rp.ID, page-1)
		if page == 2 {
			prevHref = fmt.Sprintf("/opds/browse/%s", rp.ID)
		}
		feed.Links = append(feed.Links, Link{Rel: RelPrevious, Href: prevHref, Type: feedType})
	}
	if end < total {
		nextHref := fmt.Sprintf("/opds/browse/%s?page=%d", rp.ID, page+1)
		feed.Links = append(feed.Links, Link{Rel: RelNext, Href: nextHref, Type: feedType})
	}

	for i, item := range slice {
		updated := item.ModTime.UTC().Format(time.RFC3339)
		if item.IsDir {
			feed.Entries = append(feed.Entries, Entry{
				ID:      "urn:comic-opds:" + item.ID,
				Title:   item.Title,
				Updated: updated,
				Links: []Link{
					{
						Rel:  RelSubsection,
						Href: "/opds/browse/" + item.ID,
						Type: MimeAcquisition,
					},
				},
			})
			continue
		}

		res := results[i]
		if res.err != nil {
			log.Printf("opds: skipping unreadable comic %s: %v", item.Full, res.err)
			continue
		}
		if len(res.info.Pages) == 0 {
			log.Printf("opds: skipping comic with 0 pages: %s", item.Full)
			continue
		}

		page0Mime := res.info.Pages[0].MimeType
		archiveMime := archive.ArchiveMimeType(res.info.Format, item.Name)
		feed.Entries = append(feed.Entries, Entry{
			ID:      "urn:comic-opds:" + item.ID,
			Title:   item.Title,
			Updated: updated,
			Links: []Link{
				{
					Rel:  RelThumbnail,
					Href: "/opds/thumb/" + item.ID,
					Type: "image/jpeg",
				},
				{
					Rel:  RelImage,
					Href: "/opds/stream/" + item.ID + "/0?zero_based=true",
					Type: page0Mime,
				},
				{
					Rel:      RelPSEStream,
					Href:     "/opds/stream/" + item.ID + "/{pageNumber}?zero_based=true",
					Type:     page0Mime,
					PSECount: len(res.info.Pages),
				},
				{
					Rel:    RelAcquisition,
					Href:   "/opds/download/" + item.ID,
					Type:   archiveMime,
					Length: item.Size,
				},
			},
		})
	}

	writeFeed(w, feedType, feed)
}

func (h *Handler) handleThumb(w http.ResponseWriter, r *http.Request) {
	cfg := h.cfgMgr.Get()
	id := r.PathValue("id")

	rp, err := library.Resolve(cfg.Roots, id)
	if err != nil {
		writeResolveError(w, err)
		return
	}
	if rp.Info.IsDir() {
		http.Error(w, "Not a comic file", http.StatusBadRequest)
		return
	}

	info, err := h.meta.GetWithStat(rp.FullPath, rp.Info.ModTime().UnixNano(), rp.Info.Size())
	if err != nil {
		http.Error(w, "Failed to inspect comic", http.StatusInternalServerError)
		return
	}

	thumbPath, etag, err := h.thumbs.GetOrCreate(rp.FullPath, info)
	if err != nil {
		log.Printf("opds: thumb failed for %s: %v", rp.FullPath, err)
		http.Error(w, "Failed to generate thumbnail", http.StatusInternalServerError)
		return
	}

	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, max-age=604800")
	if matchETag(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	http.ServeFile(w, r, thumbPath)
}

func (h *Handler) handleStream(w http.ResponseWriter, r *http.Request) {
	cfg := h.cfgMgr.Get()
	id := r.PathValue("id")
	rawPage := r.PathValue("page")

	pageNum, err := strconv.Atoi(rawPage)
	if err != nil {
		http.Error(w, "Invalid page number", http.StatusBadRequest)
		return
	}

	// OPDS-PSE v1.1 (Panels) uses 0-based page numbering by default.
	// Support ?zero_based=false for legacy 1-based clients.
	pageIdx := pageNum
	if strings.EqualFold(r.URL.Query().Get("zero_based"), "false") {
		pageIdx = pageNum - 1
	}

	rp, err := library.Resolve(cfg.Roots, id)
	if err != nil {
		writeResolveError(w, err)
		return
	}
	if rp.Info.IsDir() {
		http.Error(w, "Not a comic file", http.StatusBadRequest)
		return
	}

	info, err := h.meta.GetWithStat(rp.FullPath, rp.Info.ModTime().UnixNano(), rp.Info.Size())
	if err != nil {
		http.Error(w, "Failed to inspect comic", http.StatusInternalServerError)
		return
	}

	if pageIdx < 0 || pageIdx >= len(info.Pages) {
		http.Error(w, "Page out of range", http.StatusNotFound)
		return
	}

	etag := pageETag(rp.ID, info.ModTime, info.FileSize, pageIdx)
	w.Header().Set("ETag", etag)
	// Prevent iOS URLCache from persisting large streamed comic pages on disk (low-storage iPad).
	w.Header().Set("Cache-Control", "no-store")
	if matchETag(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	rc, mimeType, size, err := h.engine.OpenPage(r.Context(), rp.FullPath, info, pageIdx)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		log.Printf("opds: stream page %d failed for %s: %v", pageIdx, rp.FullPath, err)
		http.Error(w, "Failed to read comic page", http.StatusInternalServerError)
		return
	}
	defer rc.Close()

	w.Header().Set("Content-Type", mimeType)
	if size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

func (h *Handler) handleDownload(w http.ResponseWriter, r *http.Request) {
	cfg := h.cfgMgr.Get()
	id := r.PathValue("id")

	rp, err := library.Resolve(cfg.Roots, id)
	if err != nil {
		writeResolveError(w, err)
		return
	}
	if rp.Info.IsDir() {
		http.Error(w, "Not a comic file", http.StatusBadRequest)
		return
	}

	f, err := os.Open(rp.FullPath)
	if err != nil {
		http.Error(w, "Failed to open file", http.StatusInternalServerError)
		return
	}
	defer f.Close()

	format, _ := archive.DetectFormat(rp.FullPath)
	w.Header().Set("Content-Type", archive.ArchiveMimeType(format, rp.Info.Name()))
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename=%q`, rp.Info.Name()))
	http.ServeContent(w, r, rp.Info.Name(), rp.Info.ModTime(), f)
}

func writeResolveError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, library.ErrInvalidID), errors.Is(err, library.ErrPathEscape):
		http.Error(w, "Invalid path", http.StatusBadRequest)
	case errors.Is(err, library.ErrRootNotFound), errors.Is(err, os.ErrNotExist):
		http.Error(w, "Not found", http.StatusNotFound)
	default:
		http.Error(w, "Access error", http.StatusInternalServerError)
	}
}

func pageETag(id string, modTime, size int64, pageIdx int) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%d\x00%d\x00%d", id, modTime, size, pageIdx)
	return `"` + hex.EncodeToString(h.Sum(nil))[:20] + `"`
}

func matchETag(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" {
		return false
	}
	for _, part := range strings.Split(ifNoneMatch, ",") {
		p := strings.TrimSpace(part)
		if p == "*" || p == etag || strings.TrimPrefix(p, "W/") == etag {
			return true
		}
	}
	return false
}
