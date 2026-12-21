package archive

import (
	"archive/zip"
	"bytes"
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/nwaples/rardecode/v2"
)

// Format identifies the actual archive container detected via magic bytes.
type Format string

const (
	FormatZIP Format = "zip"
	FormatRAR Format = "rar"
)

// PageEntry describes a single image page inside an archive.
type PageEntry struct {
	Name     string `json:"name"`
	MimeType string `json:"mime"`
	Size     int64  `json:"size"`
}

// ArchiveInfo contains lightweight structural metadata about a comic archive.
type ArchiveInfo struct {
	Format   Format      `json:"format"`
	Solid    bool        `json:"solid"`
	ModTime  int64       `json:"mtime"`
	FileSize int64       `json:"size"`
	Pages    []PageEntry `json:"pages"`
}

// IsComicExtension checks whether a file extension is a supported comic container.
func IsComicExtension(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return ext == ".cbz" || ext == ".cbr" || ext == ".zip" || ext == ".rar"
}

// ArchiveMimeType returns the OPDS acquisition MIME type for a comic archive.
func ArchiveMimeType(format Format, filename string) string {
	switch format {
	case FormatZIP:
		return "application/vnd.comicbook+zip"
	case FormatRAR:
		return "application/vnd.comicbook-rar"
	default:
		if strings.EqualFold(filepath.Ext(filename), ".cbr") {
			return "application/vnd.comicbook-rar"
		}
		return "application/vnd.comicbook+zip"
	}
}

// ImageMimeByExt returns the HTTP Content-Type for supported comic image extensions.
func ImageMimeByExt(name string) (string, bool) {
	switch strings.ToLower(path.Ext(name)) {
	case ".jpg", ".jpeg":
		return "image/jpeg", true
	case ".png":
		return "image/png", true
	case ".webp":
		return "image/webp", true
	case ".gif":
		return "image/gif", true
	case ".bmp":
		return "image/bmp", true
	case ".avif":
		return "image/avif", true
	default:
		return "", false
	}
}

// IsValidImageEntry filters out macOS forks, hidden files, directories, and non-images.
func IsValidImageEntry(entryName string) (string, bool) {
	normalized := strings.ReplaceAll(entryName, "\\", "/")
	if strings.HasSuffix(normalized, "/") {
		return "", false
	}
	parts := strings.Split(normalized, "/")
	for _, seg := range parts {
		if seg == "" || seg == "__MACOSX" || strings.HasPrefix(seg, ".") {
			return "", false
		}
	}
	base := parts[len(parts)-1]
	if strings.EqualFold(base, "Thumbs.db") {
		return "", false
	}
	return ImageMimeByExt(base)
}

// DetectFormat inspects file magic bytes to identify ZIP vs RAR regardless of filename extension.
func DetectFormat(filePath string) (Format, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	var hdr [8]byte
	n, err := io.ReadFull(f, hdr[:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", err
	}
	b := hdr[:n]

	// ZIP magic: PK\x03\x04 (local header), PK\x05\x06 (empty archive), PK\x07\x08 (spanned)
	if len(b) >= 4 && b[0] == 'P' && b[1] == 'K' &&
		((b[2] == 3 && b[3] == 4) || (b[2] == 5 && b[3] == 6) || (b[2] == 7 && b[3] == 8)) {
		return FormatZIP, nil
	}
	// RAR4: Rar!\x1a\x07\x00  |  RAR5: Rar!\x1a\x07\x01\x00
	if len(b) >= 7 && bytes.Equal(b[:6], []byte{'R', 'a', 'r', '!', 0x1a, 0x07}) {
		return FormatRAR, nil
	}

	return "", fmt.Errorf("unsupported or corrupted archive format: %s", filepath.Base(filePath))
}

// Inspect reads only archive headers (no decompression) and returns sorted image metadata.
func Inspect(filePath string) (*ArchiveInfo, error) {
	st, err := os.Stat(filePath)
	if err != nil {
		return nil, err
	}
	format, err := DetectFormat(filePath)
	if err != nil {
		return nil, err
	}

	info := &ArchiveInfo{
		Format:   format,
		ModTime:  st.ModTime().UnixNano(),
		FileSize: st.Size(),
	}

	switch format {
	case FormatZIP:
		zr, err := zip.OpenReader(filePath)
		if err != nil {
			return nil, fmt.Errorf("open zip %s: %w", filePath, err)
		}
		defer zr.Close()

		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			mimeType, ok := IsValidImageEntry(f.Name)
			if !ok {
				continue
			}
			info.Pages = append(info.Pages, PageEntry{
				Name:     f.Name,
				MimeType: mimeType,
				Size:     int64(f.UncompressedSize64),
			})
		}

	case FormatRAR:
		files, err := rardecode.List(filePath)
		if err != nil {
			return nil, fmt.Errorf("list rar %s: %w", filePath, err)
		}
		for _, f := range files {
			if f.IsDir {
				continue
			}
			mimeType, ok := IsValidImageEntry(f.Name)
			if !ok {
				continue
			}
			if f.Solid {
				info.Solid = true
			}
			info.Pages = append(info.Pages, PageEntry{
				Name:     f.Name,
				MimeType: mimeType,
				Size:     f.UnPackedSize,
			})
		}
	}

	sort.Slice(info.Pages, func(i, j int) bool {
		return NaturalLess(info.Pages[i].Name, info.Pages[j].Name)
	})
	return info, nil
}

// openHandle caches an open ZIP handle or parsed non-solid RAR file table in RAM
// so sequential page flips avoid re-reading headers.
type openHandle struct {
	key      string
	format   Format
	zipRC    *zip.ReadCloser
	zipIndex map[string]*zip.File
	rarIndex map[string]*rardecode.File
	refs     int
	evicted  bool
}

func (h *openHandle) closeUnlocked() {
	if h.zipRC != nil {
		_ = h.zipRC.Close()
		h.zipRC = nil
	}
}

// Engine coordinates high-speed page streaming across CBZ, non-solid CBR, and solid CBR.
type Engine struct {
	mu      sync.Mutex
	maxOpen int
	lru     *list.List
	handles map[string]*list.Element
	scratch *ScratchCache
	rarSem  chan struct{}
}

// NewEngine creates an archive streaming engine with an open-handle LRU,
// bounded RAR decompression concurrency, and a progressive solid-CBR scratch cache.
func NewEngine(scratch *ScratchCache, maxOpen int) *Engine {
	if maxOpen <= 0 {
		maxOpen = 8
	}
	rarConcurrency := runtime.NumCPU()
	if rarConcurrency < 2 {
		rarConcurrency = 2
	}
	if rarConcurrency > 4 {
		rarConcurrency = 4
	}
	return &Engine{
		maxOpen: maxOpen,
		lru:     list.New(),
		handles: make(map[string]*list.Element, maxOpen),
		scratch: scratch,
		rarSem:  make(chan struct{}, rarConcurrency),
	}
}

// SetMaxOpen updates the maximum number of cached open archive handles.
func (e *Engine) SetMaxOpen(maxOpen int) {
	if maxOpen <= 0 {
		return
	}
	e.mu.Lock()
	e.maxOpen = maxOpen
	e.evictHandlesUnlocked()
	e.mu.Unlock()
}

// Close releases all cached open archive handles.
func (e *Engine) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for el := e.lru.Front(); el != nil; el = el.Next() {
		h := el.Value.(*openHandle)
		h.evicted = true
		if h.refs == 0 {
			h.closeUnlocked()
		}
	}
	e.lru.Init()
	clear(e.handles)
}

// OpenPage opens a stream for a specific 0-based page index, respecting ctx cancellation.
func (e *Engine) OpenPage(ctx context.Context, filePath string, info *ArchiveInfo, pageIdx int) (io.ReadCloser, string, int64, error) {
	if pageIdx < 0 || pageIdx >= len(info.Pages) {
		return nil, "", 0, fmt.Errorf("page %d out of range [0,%d)", pageIdx, len(info.Pages))
	}
	if err := ctx.Err(); err != nil {
		return nil, "", 0, err
	}
	page := info.Pages[pageIdx]

	switch info.Format {
	case FormatZIP:
		return e.openZIPPage(filePath, info, page)
	case FormatRAR:
		if !info.Solid {
			return e.openNonSolidRARPage(ctx, filePath, info, page)
		}
		return e.openSolidRARPage(ctx, filePath, info, pageIdx, page)
	default:
		return nil, "", 0, fmt.Errorf("unsupported format %q", info.Format)
	}
}

func (e *Engine) handleKey(filePath string, info *ArchiveInfo) string {
	return fmt.Sprintf("%s\x00%d\x00%d", filePath, info.ModTime, info.FileSize)
}

func (e *Engine) acquireHandle(filePath string, info *ArchiveInfo) (*openHandle, error) {
	key := e.handleKey(filePath, info)

	e.mu.Lock()
	if el, ok := e.handles[key]; ok {
		e.lru.MoveToFront(el)
		h := el.Value.(*openHandle)
		h.refs++
		e.mu.Unlock()
		return h, nil
	}
	e.mu.Unlock()

	h := &openHandle{
		key:    key,
		format: info.Format,
		refs:   1,
	}

	switch info.Format {
	case FormatZIP:
		zr, err := zip.OpenReader(filePath)
		if err != nil {
			return nil, fmt.Errorf("open zip %s: %w", filePath, err)
		}
		idx := make(map[string]*zip.File, len(zr.File))
		for _, f := range zr.File {
			idx[f.Name] = f
		}
		h.zipRC = zr
		h.zipIndex = idx

	case FormatRAR:
		files, err := rardecode.List(filePath)
		if err != nil {
			return nil, fmt.Errorf("list rar %s: %w", filePath, err)
		}
		idx := make(map[string]*rardecode.File, len(files))
		for _, f := range files {
			if !f.IsDir {
				idx[f.Name] = f
			}
		}
		h.rarIndex = idx
	}

	e.mu.Lock()
	if el, ok := e.handles[key]; ok {
		h.closeUnlocked()
		e.lru.MoveToFront(el)
		existing := el.Value.(*openHandle)
		existing.refs++
		e.mu.Unlock()
		return existing, nil
	}
	el := e.lru.PushFront(h)
	e.handles[key] = el
	e.evictHandlesUnlocked()
	e.mu.Unlock()

	return h, nil
}

func (e *Engine) releaseHandle(h *openHandle) {
	e.mu.Lock()
	h.refs--
	if h.refs <= 0 && h.evicted {
		h.closeUnlocked()
	}
	e.mu.Unlock()
}

func (e *Engine) evictHandlesUnlocked() {
	for e.lru.Len() > e.maxOpen {
		back := e.lru.Back()
		if back == nil {
			break
		}
		h := back.Value.(*openHandle)
		e.lru.Remove(back)
		delete(e.handles, h.key)
		h.evicted = true
		if h.refs <= 0 {
			h.closeUnlocked()
		}
	}
}

type handleReadCloser struct {
	io.ReadCloser
	release func()
	once    sync.Once
}

func (r *handleReadCloser) Close() error {
	err := r.ReadCloser.Close()
	r.once.Do(r.release)
	return err
}

func (e *Engine) openZIPPage(filePath string, info *ArchiveInfo, page PageEntry) (io.ReadCloser, string, int64, error) {
	h, err := e.acquireHandle(filePath, info)
	if err != nil {
		return nil, "", 0, err
	}
	zf, ok := h.zipIndex[page.Name]
	if !ok {
		e.releaseHandle(h)
		return nil, "", 0, fmt.Errorf("zip entry %q not found", page.Name)
	}
	rc, err := zf.Open()
	if err != nil {
		e.releaseHandle(h)
		return nil, "", 0, err
	}
	return &handleReadCloser{
		ReadCloser: rc,
		release:    func() { e.releaseHandle(h) },
	}, page.MimeType, int64(zf.UncompressedSize64), nil
}

func (e *Engine) openNonSolidRARPage(ctx context.Context, filePath string, info *ArchiveInfo, page PageEntry) (io.ReadCloser, string, int64, error) {
	// Bound concurrent RAR decompressions so fast scrubbing in Panels cannot spike CPU/RAM on Raspberry Pi.
	select {
	case e.rarSem <- struct{}{}:
	case <-ctx.Done():
		return nil, "", 0, ctx.Err()
	}

	h, err := e.acquireHandle(filePath, info)
	if err != nil {
		<-e.rarSem
		return nil, "", 0, err
	}
	rf, ok := h.rarIndex[page.Name]
	if !ok {
		e.releaseHandle(h)
		<-e.rarSem
		return nil, "", 0, fmt.Errorf("rar entry %q not found", page.Name)
	}
	rc, err := rf.Open()
	if err != nil {
		e.releaseHandle(h)
		<-e.rarSem
		return nil, "", 0, err
	}
	return &handleReadCloser{
		ReadCloser: rc,
		release: func() {
			e.releaseHandle(h)
			<-e.rarSem
		},
	}, page.MimeType, rf.UnPackedSize, nil
}

func (e *Engine) openSolidRARPage(ctx context.Context, filePath string, info *ArchiveInfo, pageIdx int, page PageEntry) (io.ReadCloser, string, int64, error) {
	ext := strings.ToLower(filepath.Ext(page.Name))
	key := ScratchKey(filePath, info.ModTime, info.FileSize)

	// Fast path: page already on disk in scratch cache.
	if e.scratch != nil {
		if diskPath, ok := e.scratch.PagePath(key, pageIdx, ext); ok {
			return openDiskFile(diskPath, page.MimeType)
		}
	}

	// Cover optimization: for page 0 (e.g. thumbnail generation while browsing a folder),
	// stream directly to page 0 without triggering full scratch extraction.
	if pageIdx == 0 {
		return streamSingleFromSolidRAR(filePath, page)
	}

	// Progressive extraction: serve pageIdx the moment the sequential extractor passes it.
	if e.scratch != nil {
		diskPath, err := e.scratch.WaitForPage(ctx, filePath, info, pageIdx, ext)
		if err != nil {
			return nil, "", 0, err
		}
		return openDiskFile(diskPath, page.MimeType)
	}

	return streamSingleFromSolidRAR(filePath, page)
}

func openDiskFile(diskPath, mimeType string) (io.ReadCloser, string, int64, error) {
	f, err := os.Open(diskPath)
	if err != nil {
		return nil, "", 0, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, "", 0, err
	}
	return f, mimeType, st.Size(), nil
}

type solidSingleReader struct {
	rc *rardecode.ReadCloser
}

func (s *solidSingleReader) Read(p []byte) (int, error) { return s.rc.Read(p) }
func (s *solidSingleReader) Close() error               { return s.rc.Close() }

func streamSingleFromSolidRAR(filePath string, page PageEntry) (io.ReadCloser, string, int64, error) {
	rc, err := rardecode.OpenReader(filePath)
	if err != nil {
		return nil, "", 0, fmt.Errorf("open solid rar %s: %w", filePath, err)
	}
	for {
		hdr, err := rc.Next()
		if err != nil {
			_ = rc.Close()
			if errors.Is(err, io.EOF) {
				return nil, "", 0, fmt.Errorf("page %q not found in solid rar", page.Name)
			}
			return nil, "", 0, err
		}
		if hdr.IsDir {
			continue
		}
		if hdr.Name == page.Name {
			return &solidSingleReader{rc: rc}, page.MimeType, hdr.UnPackedSize, nil
		}
	}
}
