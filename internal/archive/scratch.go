package archive

import (
	"context"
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
	mu        sync.Mutex
	cond      *sync.Cond
	dir       string
	extracted map[int]bool
	done      bool
	err       error
}

// ScratchCache unpacks solid CBR archives sequentially once into a bounded
// LRU directory on disk, serving each page progressively the instant it is
// extracted instead of blocking until the entire comic finishes unpacking.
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

// PagePath returns the extracted page path if already present on disk.
func (s *ScratchCache) PagePath(key string, pageIdx int, ext string) (string, bool) {
	target := filepath.Join(s.dir, key, pageFileName(pageIdx, ext))
	if st, err := os.Stat(target); err == nil && !st.IsDir() {
		now := time.Now()
		_ = os.Chtimes(filepath.Join(s.dir, key), now, now)
		return target, true
	}
	return "", false
}

// WaitForPage ensures progressive extraction of a solid RAR is running and
// returns the disk path of pageIdx as soon as that specific page is unpacked,
// respecting ctx cancellation without aborting background progress for other pages.
func (s *ScratchCache) WaitForPage(ctx context.Context, archivePath string, info *ArchiveInfo, pageIdx int, ext string) (string, error) {
	key := ScratchKey(archivePath, info.ModTime, info.FileSize)
	finalDir := filepath.Join(s.dir, key)
	targetPath := filepath.Join(finalDir, pageFileName(pageIdx, ext))

	// Fast path: page already on disk (either fully unpacked or already passed by progressive worker).
	if st, err := os.Stat(targetPath); err == nil && !st.IsDir() {
		now := time.Now()
		_ = os.Chtimes(finalDir, now, now)
		return targetPath, nil
	}

	s.mu.Lock()
	call, exists := s.inflight[key]
	if !exists {
		call = &inflightExtract{
			dir:       finalDir,
			extracted: make(map[int]bool, len(info.Pages)),
		}
		call.cond = sync.NewCond(&call.mu)
		s.inflight[key] = call
		go s.runProgressiveExtract(key, archivePath, info, call)
	}
	s.mu.Unlock()

	// Wake condition waiter if the caller's HTTP context is cancelled.
	stopWatch := context.AfterFunc(ctx, func() {
		call.mu.Lock()
		call.cond.Broadcast()
		call.mu.Unlock()
	})
	defer stopWatch()

	call.mu.Lock()
	defer call.mu.Unlock()
	for {
		if call.extracted[pageIdx] {
			return targetPath, nil
		}
		if call.done {
			if call.err != nil {
				return "", call.err
			}
			if st, err := os.Stat(targetPath); err == nil && !st.IsDir() {
				return targetPath, nil
			}
			return "", fmt.Errorf("page %d not found after solid rar extraction", pageIdx)
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		call.cond.Wait()
	}
}

func (s *ScratchCache) runProgressiveExtract(key, archivePath string, info *ArchiveInfo, call *inflightExtract) {
	err := s.extractSolidRARProgressive(archivePath, info, call)

	call.mu.Lock()
	call.done = true
	call.err = err
	call.cond.Broadcast()
	call.mu.Unlock()

	s.mu.Lock()
	delete(s.inflight, key)
	s.mu.Unlock()

	if err == nil {
		_ = s.evictIfNeeded(key)
	}
}

func (s *ScratchCache) extractSolidRARProgressive(archivePath string, info *ArchiveInfo, call *inflightExtract) error {
	finalDir := call.dir
	if err := os.MkdirAll(finalDir, 0o700); err != nil {
		return fmt.Errorf("create scratch dir %s: %w", finalDir, err)
	}

	// If already completely extracted before we started, mark all pages available.
	if _, err := os.Stat(filepath.Join(finalDir, ".ready")); err == nil {
		call.mu.Lock()
		for i := range info.Pages {
			call.extracted[i] = true
		}
		call.cond.Broadcast()
		call.mu.Unlock()
		return nil
	}

	nameToIndex := make(map[string]int, len(info.Pages))
	for i, p := range info.Pages {
		nameToIndex[p.Name] = i
	}

	rc, err := rardecode.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("open solid rar %s: %w", archivePath, err)
	}
	defer rc.Close()

	extractedCount := 0
	for {
		hdr, err := rc.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read solid rar %s: %w", archivePath, err)
		}
		if hdr.IsDir {
			continue
		}
		idx, ok := nameToIndex[hdr.Name]
		if !ok {
			continue
		}

		ext := strings.ToLower(filepath.Ext(hdr.Name))
		dstPath := filepath.Join(finalDir, pageFileName(idx, ext))

		// Write each page atomically so concurrent readers never observe partial files.
		tmpPath := dstPath + ".tmp"
		out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return fmt.Errorf("create scratch page %s: %w", tmpPath, err)
		}
		_, copyErr := io.Copy(out, rc)
		closeErr := out.Close()
		if copyErr != nil {
			_ = os.Remove(tmpPath)
			return fmt.Errorf("extract page %s: %w", hdr.Name, copyErr)
		}
		if closeErr != nil {
			_ = os.Remove(tmpPath)
			return fmt.Errorf("close scratch page %s: %w", tmpPath, closeErr)
		}
		if err := os.Rename(tmpPath, dstPath); err != nil {
			_ = os.Remove(tmpPath)
			return fmt.Errorf("commit scratch page %s: %w", dstPath, err)
		}

		extractedCount++
		call.mu.Lock()
		call.extracted[idx] = true
		call.cond.Broadcast()
		call.mu.Unlock()
	}

	if extractedCount == 0 {
		return errors.New("no image pages extracted from solid rar")
	}
	_ = os.WriteFile(filepath.Join(finalDir, ".ready"), []byte("ok"), 0o600)
	now := time.Now()
	_ = os.Chtimes(finalDir, now, now)
	return nil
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
	activeKeys := make(map[string]bool, len(s.inflight))
	for k := range s.inflight {
		activeKeys[k] = true
	}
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

	sort.Slice(items, func(i, j int) bool {
		return items[i].modTime.Before(items[j].modTime)
	})

	for _, it := range items {
		if total <= maxBytes {
			break
		}
		if it.name == keepKey || activeKeys[it.name] {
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

// Purge deletes all non-active cached solid-CBR extractions.
func (s *ScratchCache) Purge() error {
	s.mu.Lock()
	activeKeys := make(map[string]bool, len(s.inflight))
	for k := range s.inflight {
		activeKeys[k] = true
	}
	s.mu.Unlock()

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if activeKeys[e.Name()] {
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
