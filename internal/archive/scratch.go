package archive

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nwaples/rardecode/v2"
)

// ScratchStats reports disk usage of the solid-CBR active reading cache.
type ScratchStats struct {
	Entries   int
	SizeBytes int64
	MaxBytes  int64
}

type inflightExtract struct {
	done chan struct{}
	dir  string
	err  error
}

// ScratchCache unpacks solid CBR archives sequentially once into a bounded
// LRU directory on disk so subsequent page requests are served in ~1-2ms.
type ScratchCache struct {
	mu       sync.Mutex
	dir      string
	maxBytes int64
	inflight map[string]*inflightExtract
}

// NewScratchCache creates a bounded scratch directory manager.
func NewScratchCache(dir string, maxBytes int64) (*ScratchCache, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create scratch dir %s: %w", dir, err)
	}
	if maxBytes <= 0 {
		maxBytes = 512 * 1024 * 1024
	}
	return &ScratchCache{
		dir:      dir,
		maxBytes: maxBytes,
		inflight: make(map[string]*inflightExtract),
	}, nil
}

// SetMaxBytes updates the scratch cache limit at runtime.
func (s *ScratchCache) SetMaxBytes(maxBytes int64) {
	if maxBytes <= 0 {
		return
	}
	s.mu.Lock()
	s.maxBytes = maxBytes
	s.mu.Unlock()
	_ = s.evictIfNeeded("")
}

// ScratchKey returns a deterministic directory name for (path, mtime, size).
func ScratchKey(path string, modTime, size int64) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%d\x00%d", path, modTime, size)
	return hex.EncodeToString(h.Sum(nil))[:24]
}

// PagePath returns the extracted page path if the archive is already unpacked.
func (s *ScratchCache) PagePath(key string, pageIdx int, ext string) (string, bool) {
	target := filepath.Join(s.dir, key, pageFileName(pageIdx, ext))
	if st, err := os.Stat(target); err == nil && !st.IsDir() {
		now := time.Now()
		_ = os.Chtimes(filepath.Join(s.dir, key), now, now)
		return target, true
	}
	return "", false
}

// EnsureExtracted unpacks all image entries of a solid RAR sequentially once,
// coalescing concurrent requests for the same archive.
func (s *ScratchCache) EnsureExtracted(archivePath string, info *ArchiveInfo) (string, error) {
	key := ScratchKey(archivePath, info.ModTime, info.FileSize)
	finalDir := filepath.Join(s.dir, key)
	readyMarker := filepath.Join(finalDir, ".ready")

	if _, err := os.Stat(readyMarker); err == nil {
		now := time.Now()
		_ = os.Chtimes(finalDir, now, now)
		return finalDir, nil
	}

	s.mu.Lock()
	if call, ok := s.inflight[key]; ok {
		s.mu.Unlock()
		<-call.done
		return call.dir, call.err
	}
	call := &inflightExtract{done: make(chan struct{})}
	s.inflight[key] = call
	s.mu.Unlock()

	dir, err := s.extractSolidRAR(archivePath, info, finalDir)

	s.mu.Lock()
	call.dir = dir
	call.err = err
	close(call.done)
	delete(s.inflight, key)
	s.mu.Unlock()

	if err == nil {
		_ = s.evictIfNeeded(key)
	}
	return dir, err
}

func (s *ScratchCache) extractSolidRAR(archivePath string, info *ArchiveInfo, finalDir string) (string, error) {
	// Re-check in case another goroutine finished just before we locked.
	if _, err := os.Stat(filepath.Join(finalDir, ".ready")); err == nil {
		return finalDir, nil
	}

	nameToIndex := make(map[string]int, len(info.Pages))
	for i, p := range info.Pages {
		nameToIndex[p.Name] = i
	}

	tmpDir, err := os.MkdirTemp(s.dir, ".extract-*")
	if err != nil {
		return "", fmt.Errorf("create temp scratch dir: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }

	rc, err := rardecode.OpenReader(archivePath)
	if err != nil {
		cleanup()
		return "", fmt.Errorf("open solid rar %s: %w", archivePath, err)
	}
	defer rc.Close()

	extracted := 0
	for {
		hdr, err := rc.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			cleanup()
			return "", fmt.Errorf("read solid rar %s: %w", archivePath, err)
		}
		if hdr.IsDir {
			continue
		}
		idx, ok := nameToIndex[hdr.Name]
		if !ok {
			continue
		}

		ext := strings.ToLower(filepath.Ext(hdr.Name))
		dstPath := filepath.Join(tmpDir, pageFileName(idx, ext))
		out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			cleanup()
			return "", fmt.Errorf("create scratch page %s: %w", dstPath, err)
		}
		_, copyErr := io.Copy(out, rc)
		closeErr := out.Close()
		if copyErr != nil {
			cleanup()
			return "", fmt.Errorf("extract page %s: %w", hdr.Name, copyErr)
		}
		if closeErr != nil {
			cleanup()
			return "", fmt.Errorf("close scratch page %s: %w", dstPath, closeErr)
		}
		extracted++
	}

	if extracted == 0 {
		cleanup()
		return "", errors.New("no image pages extracted from solid rar")
	}

	if err := os.WriteFile(filepath.Join(tmpDir, ".ready"), []byte("ok"), 0o600); err != nil {
		cleanup()
		return "", err
	}

	_ = os.RemoveAll(finalDir)
	if err := os.Rename(tmpDir, finalDir); err != nil {
		cleanup()
		return "", fmt.Errorf("commit scratch dir: %w", err)
	}
	return finalDir, nil
}

func pageFileName(pageIdx int, ext string) string {
	if ext == "" {
		ext = ".img"
	}
	return fmt.Sprintf("%06d%s", pageIdx, ext)
}

func (s *ScratchCache) evictIfNeeded(keepKey string) error {
	s.mu.Lock()
	maxBytes := s.maxBytes
	s.mu.Unlock()

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}

	type item struct {
		name    string
		path    string
		size    int64
		modTime time.Time
	}

	var items []item
	var total int64
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		full := filepath.Join(s.dir, e.Name())
		st, err := e.Info()
		if err != nil {
			continue
		}
		sz := dirSize(full)
		total += sz
		items = append(items, item{
			name:    e.Name(),
			path:    full,
			size:    sz,
			modTime: st.ModTime(),
		})
	}

	if total <= maxBytes {
		return nil
	}

	// Evict least-recently-used first, never deleting keepKey if possible.
	sort.Slice(items, func(i, j int) bool {
		return items[i].modTime.Before(items[j].modTime)
	})

	for _, it := range items {
		if total <= maxBytes {
			break
		}
		if it.name == keepKey {
			continue
		}
		if err := os.RemoveAll(it.path); err == nil {
			total -= it.size
		}
	}
	return nil
}

// Stats computes current scratch directory usage.
func (s *ScratchCache) Stats() ScratchStats {
	s.mu.Lock()
	maxBytes := s.maxBytes
	s.mu.Unlock()

	stats := ScratchStats{MaxBytes: maxBytes}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return stats
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		stats.Entries++
		stats.SizeBytes += dirSize(filepath.Join(s.dir, e.Name()))
	}
	return stats
}

// Purge deletes all cached solid-CBR extractions.
func (s *ScratchCache) Purge() error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".extract-") {
			continue
		}
		_ = os.RemoveAll(filepath.Join(s.dir, e.Name()))
	}
	return nil
}

func dirSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}
