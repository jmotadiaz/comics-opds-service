package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"comic-opds/internal/archive"
)

// ThumbStats reports disk usage of the lazy cover thumbnail cache.
type ThumbStats struct {
	Files     int
	SizeBytes int64
	MaxBytes  int64
}

type inflightThumb struct {
	done chan struct{}
	path string
	etag string
	err  error
}

// ThumbnailCache generates cover thumbnails lazily on first request and stores them on disk
// with bounded LRU eviction and bounded decode concurrency for Raspberry Pi RAM safety.
type ThumbnailCache struct {
	mu       sync.Mutex
	dir      string
	width    int
	quality  int
	maxBytes int64
	engine   *archive.Engine
	inflight map[string]*inflightThumb
	sem      chan struct{}
	writes   atomic.Uint64
}

// NewThumbnailCache initializes the disk thumbnail cache.
func NewThumbnailCache(dir string, width, quality int, maxBytes int64, engine *archive.Engine) (*ThumbnailCache, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create thumb cache dir %s: %w", dir, err)
	}
	if width <= 0 {
		width = 320
	}
	if quality <= 0 || quality > 100 {
		quality = 80
	}
	if maxBytes <= 0 {
		maxBytes = 256 * 1024 * 1024
	}
	workers := runtime.NumCPU()
	if workers < 2 {
		workers = 2
	}
	if workers > 4 {
		workers = 4
	}
	return &ThumbnailCache{
		dir:      dir,
		width:    width,
		quality:  quality,
		maxBytes: maxBytes,
		engine:   engine,
		inflight: make(map[string]*inflightThumb),
		sem:      make(chan struct{}, workers),
	}, nil
}

// UpdateConfig adjusts runtime thumbnail dimensions, quality, and disk cap.
func (t *ThumbnailCache) UpdateConfig(width, quality int, maxBytes int64) {
	t.mu.Lock()
	if width > 0 {
		t.width = width
	}
	if quality > 0 && quality <= 100 {
		t.quality = quality
	}
	if maxBytes > 0 {
		t.maxBytes = maxBytes
	}
	t.mu.Unlock()
	_ = t.evictIfNeeded("")
}

// GetOrCreate returns the cached JPEG thumbnail file path and its ETag.
func (t *ThumbnailCache) GetOrCreate(comicPath string, info *archive.ArchiveInfo) (string, string, error) {
	if len(info.Pages) == 0 {
		return "", "", fmt.Errorf("comic %s has no pages", filepath.Base(comicPath))
	}

	t.mu.Lock()
	width := t.width
	quality := t.quality
	t.mu.Unlock()

	key := thumbKey(comicPath, info.ModTime, info.FileSize, width, quality)
	finalPath := filepath.Join(t.dir, key+".jpg")
	etag := `"` + key + `"`

	if st, err := os.Stat(finalPath); err == nil && !st.IsDir() {
		// Touch mtime at most once per hour to avoid unnecessary SD/disk writes on Raspberry Pi.
		if time.Since(st.ModTime()) > time.Hour {
			now := time.Now()
			_ = os.Chtimes(finalPath, now, now)
		}
		return finalPath, etag, nil
	}

	t.mu.Lock()
	if call, ok := t.inflight[key]; ok {
		t.mu.Unlock()
		<-call.done
		return call.path, call.etag, call.err
	}
	call := &inflightThumb{done: make(chan struct{})}
	t.inflight[key] = call
	t.mu.Unlock()

	path, err := t.generate(comicPath, info, width, quality, finalPath)

	t.mu.Lock()
	call.path = path
	call.etag = etag
	call.err = err
	close(call.done)
	delete(t.inflight, key)
	t.mu.Unlock()

	if err == nil && t.writes.Add(1)%32 == 0 {
		go func() { _ = t.evictIfNeeded(key + ".jpg") }()
	}
	return path, etag, err
}

func (t *ThumbnailCache) generate(comicPath string, info *archive.ArchiveInfo, width, quality int, finalPath string) (string, error) {
	// Re-check disk before acquiring decode slot.
	if st, err := os.Stat(finalPath); err == nil && !st.IsDir() {
		return finalPath, nil
	}

	t.sem <- struct{}{}
	defer func() { <-t.sem }()

	rc, _, _, err := t.engine.OpenPage(context.Background(), comicPath, info, 0)
	if err != nil {
		return "", fmt.Errorf("open cover page: %w", err)
	}
	src, _, err := image.Decode(rc)
	_ = rc.Close()
	if err != nil {
		return "", fmt.Errorf("decode cover image: %w", err)
	}

	dst := resizeDown(src, width)

	tmp, err := os.CreateTemp(t.dir, ".thumb-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp thumb: %w", err)
	}
	tmpName := tmp.Name()
	if err := jpeg.Encode(tmp, dst, &jpeg.Options{Quality: quality}); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("encode thumb jpeg: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, finalPath); err != nil {
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("commit thumb: %w", err)
	}
	return finalPath, nil
}

func resizeDown(src image.Image, maxWidth int) image.Image {
	b := src.Bounds()
	srcW := b.Dx()
	srcH := b.Dy()
	if srcW <= 0 || srcH <= 0 || srcW <= maxWidth {
		return src
	}
	dstW := maxWidth
	dstH := int(float64(srcH) * (float64(dstW) / float64(srcW)))
	if dstH < 1 {
		dstH = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	draw.BiLinear.Scale(dst, dst.Bounds(), src, b, draw.Over, nil)
	return dst
}

func thumbKey(path string, modTime, size int64, width, quality int) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%d\x00%d\x00%d\x00%d", path, modTime, size, width, quality)
	return hex.EncodeToString(h.Sum(nil))[:24]
}

func (t *ThumbnailCache) evictIfNeeded(keepName string) error {
	t.mu.Lock()
	maxBytes := t.maxBytes
	t.mu.Unlock()

	entries, err := os.ReadDir(t.dir)
	if err != nil {
		return err
	}

	type fileItem struct {
		name    string
		size    int64
		modTime time.Time
	}

	var items []fileItem
	var total int64
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		total += info.Size()
		items = append(items, fileItem{
			name:    e.Name(),
			size:    info.Size(),
			modTime: info.ModTime(),
		})
	}

	if total <= maxBytes {
		return nil
	}

	sort.Slice(items, func(i, j int) bool {
		return items[i].modTime.Before(items[j].modTime)
	})

	// Evict down to 85% of maxBytes to avoid thrashing on every single write.
	target := (maxBytes * 85) / 100
	for _, it := range items {
		if total <= target {
			break
		}
		if it.name == keepName {
			continue
		}
		if err := os.Remove(filepath.Join(t.dir, it.name)); err == nil {
			total -= it.size
		}
	}
	return nil
}

// Stats returns current disk usage of the thumbnail cache.
func (t *ThumbnailCache) Stats() ThumbStats {
	t.mu.Lock()
	maxBytes := t.maxBytes
	t.mu.Unlock()

	stats := ThumbStats{MaxBytes: maxBytes}
	entries, err := os.ReadDir(t.dir)
	if err != nil {
		return stats
	}
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if info, err := e.Info(); err == nil {
			stats.Files++
			stats.SizeBytes += info.Size()
		}
	}
	return stats
}

// Purge deletes all cached thumbnails on disk.
func (t *ThumbnailCache) Purge() error {
	entries, err := os.ReadDir(t.dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".thumb-") {
			continue
		}
		_ = os.Remove(filepath.Join(t.dir, e.Name()))
	}
	return nil
}
