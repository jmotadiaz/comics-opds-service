package archive

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/nwaples/rardecode/v2"
	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

// ConvertOptions controls CBR/CBZ conversion and optional offline page downscaling.
type ConvertOptions struct {
	DryRun          bool   // Report what would be converted without writing or deleting files
	DeleteOriginal  bool   // Remove the source file after verifying the new .cbz
	BackupDir       string // Subdirectory in the same folder where originals are moved (e.g. "bk") when DeleteOriginal is false
	IncludeNonSolid bool   // Convert non-solid RAR archives too
	IncludeZIP      bool   // Also optimize existing CBZ/ZIP archives (useful with MaxWidth > 0)
	Overwrite       bool   // Overwrite destination .cbz if it already exists (different from source)
	MaxWidth        int                   // If > 0, downscale pages wider than MaxWidth px to JPEG (pass-through smaller pages)
	Quality         int                   // JPEG quality when downscaling (default 82)
	Workers         int                   // Concurrent resize workers (default 1)
	OnPage          func(done, total int) // Optional progress callback invoked after each page
}

// ConvertResult summarizes the outcome for a single archive.
type ConvertResult struct {
	SourcePath   string
	DestPath     string
	BackupPath   string
	Skipped      bool
	SkipReason   string
	Pages        int
	ResizedPages int
	Solid        bool
	SourceBytes  int64
	DestBytes    int64
}

type rawPageJob struct {
	seq      int
	name     string
	modified time.Time
	data     []byte
}

type processedPage struct {
	seq      int
	name     string
	modified time.Time
	data     []byte
	resized  bool
	err      error
}

// ConvertToCBZ converts a RAR (or optimizes a CBZ when IncludeZIP + MaxWidth > 0) into a
// STORE-mode CBZ for instant O(1) random-access streaming and low iPad cache footprint.
func ConvertToCBZ(srcPath string, opts ConvertOptions) (*ConvertResult, error) {
	return ConvertToCBZContext(context.Background(), srcPath, opts)
}

// ConvertToCBZContext is the context-aware version of ConvertToCBZ supporting cancellation
// between pages (cleaning up temporary files cleanly on cancel).
func ConvertToCBZContext(ctx context.Context, srcPath string, opts ConvertOptions) (*ConvertResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := Inspect(srcPath)
	if err != nil {
		return nil, err
	}

	if opts.Quality <= 0 || opts.Quality > 100 {
		opts.Quality = 82
	}

	res := &ConvertResult{
		SourcePath:  srcPath,
		Pages:       len(info.Pages),
		Solid:       info.Solid,
		SourceBytes: info.FileSize,
	}

	if len(info.Pages) == 0 {
		res.Skipped = true
		res.SkipReason = "no image pages"
		return res, nil
	}

	switch info.Format {
	case FormatZIP:
		if !opts.IncludeZIP || opts.MaxWidth <= 0 {
			res.Skipped = true
			res.SkipReason = "already ZIP"
			return res, nil
		}
		needsResize, err := zipHasWidePages(srcPath, opts.MaxWidth)
		if err != nil {
			return nil, err
		}
		if !needsResize {
			res.Skipped = true
			res.SkipReason = fmt.Sprintf("already CBZ <= %dpx", opts.MaxWidth)
			return res, nil
		}
	case FormatRAR:
		if !info.Solid && !opts.IncludeNonSolid {
			res.Skipped = true
			res.SkipReason = "non-solid RAR"
			return res, nil
		}
	default:
		res.Skipped = true
		res.SkipReason = "unsupported format"
		return res, nil
	}

	ext := filepath.Ext(srcPath)
	destPath := strings.TrimSuffix(srcPath, ext) + ".cbz"
	res.DestPath = destPath

	samePath := srcPath == destPath
	if !samePath && !opts.Overwrite {
		if _, err := os.Stat(destPath); err == nil {
			res.Skipped = true
			res.SkipReason = "destination .cbz already exists"
			return res, nil
		}
	}

	if opts.DryRun {
		if !opts.DeleteOriginal && opts.BackupDir != "" {
			res.BackupPath = filepath.Join(filepath.Dir(srcPath), opts.BackupDir, filepath.Base(srcPath))
		}
		return res, nil
	}

	dir := filepath.Dir(destPath)
	tmpFile, err := os.CreateTemp(dir, ".convert-*.cbz.tmp")
	if err != nil {
		return nil, fmt.Errorf("create temp cbz: %w", err)
	}
	tmpName := tmpFile.Name()
	cleanup := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpName)
	}

	zw := zip.NewWriter(tmpFile)
	writtenPages, resizedPages, err := writeConvertedPages(ctx, srcPath, info, zw, opts)
	if err != nil {
		cleanup()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		cleanup()
		return nil, fmt.Errorf("finalize zip: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpName)
		return nil, fmt.Errorf("close temp cbz: %w", err)
	}

	// Verify the generated CBZ before committing or touching the original.
	verifyInfo, err := Inspect(tmpName)
	if err != nil {
		_ = os.Remove(tmpName)
		return nil, fmt.Errorf("verify generated cbz: %w", err)
	}
	if len(verifyInfo.Pages) != len(info.Pages) || writtenPages != len(info.Pages) {
		_ = os.Remove(tmpName)
		return nil, fmt.Errorf("page count mismatch: source=%d written=%d verified=%d", len(info.Pages), writtenPages, len(verifyInfo.Pages))
	}

	origTime := time.Unix(0, info.ModTime)
	_ = os.Chtimes(tmpName, origTime, origTime)
	// Group-writable (0664) so users in the comicopds group (e.g. dietpi) can manage generated CBZs without sudo.
	_ = os.Chmod(tmpName, 0o664)

	if st, err := os.Stat(tmpName); err == nil {
		res.DestBytes = st.Size()
	}
	res.ResizedPages = resizedPages

	// Commit destination atomically and move/delete original safely.
	if samePath {
		if !opts.DeleteOriginal && opts.BackupDir != "" {
			bkDir := filepath.Join(dir, opts.BackupDir)
			if err := ensureSharedDir(bkDir); err != nil {
				_ = os.Remove(tmpName)
				return nil, fmt.Errorf("create backup dir %s: %w", bkDir, err)
			}
			bkPath := filepath.Join(bkDir, filepath.Base(srcPath))
			if err := os.Rename(srcPath, bkPath); err != nil {
				_ = os.Remove(tmpName)
				return nil, fmt.Errorf("move original to %s: %w", bkPath, err)
			}
			if err := os.Rename(tmpName, destPath); err != nil {
				// Roll back original on rename failure.
				_ = os.Rename(bkPath, srcPath)
				_ = os.Remove(tmpName)
				return nil, fmt.Errorf("rename %s -> %s: %w", tmpName, destPath, err)
			}
			res.BackupPath = bkPath
		} else {
			if err := os.Rename(tmpName, destPath); err != nil {
				_ = os.Remove(tmpName)
				return nil, fmt.Errorf("rename %s -> %s: %w", tmpName, destPath, err)
			}
		}
	} else {
		if err := os.Rename(tmpName, destPath); err != nil {
			_ = os.Remove(tmpName)
			return nil, fmt.Errorf("rename %s -> %s: %w", tmpName, destPath, err)
		}
		if opts.DeleteOriginal {
			if err := os.Remove(srcPath); err != nil {
				return res, fmt.Errorf("converted ok, but failed to delete original %s: %w", srcPath, err)
			}
		} else if opts.BackupDir != "" {
			bkDir := filepath.Join(dir, opts.BackupDir)
			if err := ensureSharedDir(bkDir); err != nil {
				return res, fmt.Errorf("converted ok, but failed to create backup dir %s: %w", bkDir, err)
			}
			bkPath := filepath.Join(bkDir, filepath.Base(srcPath))
			if err := os.Rename(srcPath, bkPath); err != nil {
				return res, fmt.Errorf("converted ok, but failed to move original to %s: %w", bkPath, err)
			}
			res.BackupPath = bkPath
		}
	}

	return res, nil
}

func ensureSharedDir(dir string) error {
	if err := os.MkdirAll(dir, 0o775); err != nil {
		return err
	}
	// Ensure group-writable + setgid even under default umask 0022.
	_ = os.Chmod(dir, os.ModeSetgid|0o775)
	return nil
}

func zipHasWidePages(srcPath string, maxWidth int) (bool, error) {
	zr, err := zip.OpenReader(srcPath)
	if err != nil {
		return false, err
	}
	defer zr.Close()

	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if _, ok := IsValidImageEntry(f.Name); !ok {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			continue
		}
		cfg, _, err := image.DecodeConfig(rc)
		_ = rc.Close()
		if err == nil && cfg.Width > maxWidth {
			return true, nil
		}
	}
	return false, nil
}

func writeConvertedPages(ctx context.Context, srcPath string, info *ArchiveInfo, zw *zip.Writer, opts ConvertOptions) (written int, resized int, err error) {
	// Fast streaming path when no resizing is requested (zero full-page buffering).
	if opts.MaxWidth <= 0 {
		return copyPagesDirect(ctx, srcPath, info, zw, opts.OnPage)
	}

	workers := opts.Workers
	if workers <= 0 {
		workers = 1
	}

	// Sequential 1-page-at-a-time path: absolute minimum RAM & max 1 CPU core (ideal for Raspberry Pi).
	if workers == 1 {
		return writeConvertedPagesSequential(ctx, srcPath, info, zw, opts)
	}

	jobs := make(chan rawPageJob, workers)
	results := make(chan processedPage, workers)

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				outName, outData, didResize, procErr := processPageImage(job.name, job.data, opts.MaxWidth, opts.Quality)
				results <- processedPage{
					seq:      job.seq,
					name:     outName,
					modified: job.modified,
					data:     outData,
					resized:  didResize,
					err:      procErr,
				}
			}
		}()
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	// Producer goroutine feeds pages from source archive into bounded job channel.
	var prodErr error
	go func() {
		defer close(jobs)
		prodErr = feedSourcePages(srcPath, info, jobs)
	}()

	// Consumer writes finished pages into the zip in STORE mode.
	var firstErr error
	for res := range results {
		if res.err != nil {
			if firstErr == nil {
				firstErr = res.err
			}
			continue
		}
		if firstErr != nil {
			continue
		}
		zh := &zip.FileHeader{
			Name:     res.name,
			Method:   zip.Store,
			Modified: res.modified,
		}
		w, err := zw.CreateHeader(zh)
		if err != nil {
			firstErr = fmt.Errorf("create zip entry %s: %w", res.name, err)
			continue
		}
		if _, err := w.Write(res.data); err != nil {
			firstErr = fmt.Errorf("write zip entry %s: %w", res.name, err)
			continue
		}
		written++
		if res.resized {
			resized++
		}
	}

	if firstErr != nil {
		return written, resized, firstErr
	}
	if prodErr != nil {
		return written, resized, prodErr
	}
	return written, resized, nil
}

func writeConvertedPagesSequential(ctx context.Context, srcPath string, info *ArchiveInfo, zw *zip.Writer, opts ConvertOptions) (written int, resized int, err error) {
	totalPages := len(info.Pages)
	writeOne := func(name string, modified time.Time, data []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		outName, outData, didResize, procErr := processPageImage(name, data, opts.MaxWidth, opts.Quality)
		if procErr != nil {
			return procErr
		}
		zh := &zip.FileHeader{
			Name:     outName,
			Method:   zip.Store,
			Modified: modified,
		}
		w, err := zw.CreateHeader(zh)
		if err != nil {
			return fmt.Errorf("create zip entry %s: %w", outName, err)
		}
		if _, err := w.Write(outData); err != nil {
			return fmt.Errorf("write zip entry %s: %w", outName, err)
		}
		written++
		if didResize {
			resized++
		}
		if opts.OnPage != nil {
			opts.OnPage(written, totalPages)
		}
		return nil
	}

	fallbackTime := time.Unix(0, info.ModTime)

	switch info.Format {
	case FormatRAR:
		rc, err := rardecode.OpenReader(srcPath)
		if err != nil {
			return 0, 0, fmt.Errorf("open rar %s: %w", srcPath, err)
		}
		defer rc.Close()

		for {
			if err := ctx.Err(); err != nil {
				return written, resized, err
			}
			hdr, err := rc.Next()
			if errors.Is(err, io.EOF) {
				return written, resized, nil
			}
			if err != nil {
				return written, resized, fmt.Errorf("read rar %s: %w", srcPath, err)
			}
			if hdr.IsDir {
				continue
			}
			if _, ok := IsValidImageEntry(hdr.Name); !ok {
				continue
			}
			data, err := io.ReadAll(rc)
			if err != nil {
				return written, resized, fmt.Errorf("read rar page %s: %w", hdr.Name, err)
			}
			mod := hdr.ModificationTime
			if mod.IsZero() {
				mod = fallbackTime
			}
			if err := writeOne(hdr.Name, mod, data); err != nil {
				return written, resized, err
			}
		}

	case FormatZIP:
		zr, err := zip.OpenReader(srcPath)
		if err != nil {
			return 0, 0, fmt.Errorf("open zip %s: %w", srcPath, err)
		}
		defer zr.Close()

		for _, f := range zr.File {
			if err := ctx.Err(); err != nil {
				return written, resized, err
			}
			if f.FileInfo().IsDir() {
				continue
			}
			if _, ok := IsValidImageEntry(f.Name); !ok {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return written, resized, fmt.Errorf("open zip page %s: %w", f.Name, err)
			}
			data, readErr := io.ReadAll(rc)
			_ = rc.Close()
			if readErr != nil {
				return written, resized, fmt.Errorf("read zip page %s: %w", f.Name, readErr)
			}
			mod := f.Modified
			if mod.IsZero() {
				mod = fallbackTime
			}
			if err := writeOne(f.Name, mod, data); err != nil {
				return written, resized, err
			}
		}
		return written, resized, nil

	default:
		return 0, 0, fmt.Errorf("unsupported format %q", info.Format)
	}
}

func feedSourcePages(srcPath string, info *ArchiveInfo, jobs chan<- rawPageJob) error {
	fallbackTime := time.Unix(0, info.ModTime)
	seq := 0

	switch info.Format {
	case FormatRAR:
		rc, err := rardecode.OpenReader(srcPath)
		if err != nil {
			return fmt.Errorf("open rar %s: %w", srcPath, err)
		}
		defer rc.Close()

		for {
			hdr, err := rc.Next()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("read rar %s: %w", srcPath, err)
			}
			if hdr.IsDir {
				continue
			}
			if _, ok := IsValidImageEntry(hdr.Name); !ok {
				continue
			}
			data, err := io.ReadAll(rc)
			if err != nil {
				return fmt.Errorf("read rar page %s: %w", hdr.Name, err)
			}
			mod := hdr.ModificationTime
			if mod.IsZero() {
				mod = fallbackTime
			}
			jobs <- rawPageJob{seq: seq, name: hdr.Name, modified: mod, data: data}
			seq++
		}

	case FormatZIP:
		zr, err := zip.OpenReader(srcPath)
		if err != nil {
			return fmt.Errorf("open zip %s: %w", srcPath, err)
		}
		defer zr.Close()

		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			if _, ok := IsValidImageEntry(f.Name); !ok {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return fmt.Errorf("open zip page %s: %w", f.Name, err)
			}
			data, readErr := io.ReadAll(rc)
			_ = rc.Close()
			if readErr != nil {
				return fmt.Errorf("read zip page %s: %w", f.Name, readErr)
			}
			mod := f.Modified
			if mod.IsZero() {
				mod = fallbackTime
			}
			jobs <- rawPageJob{seq: seq, name: f.Name, modified: mod, data: data}
			seq++
		}
		return nil
	default:
		return fmt.Errorf("unsupported format %q", info.Format)
	}
}

func processPageImage(name string, data []byte, maxWidth, quality int) (string, []byte, bool, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width <= maxWidth {
		// Pass through original bytes unchanged if already within maxWidth or undecodable.
		return name, data, false, nil
	}

	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		// Graceful fallback: keep original bytes if decode fails (e.g. AVIF).
		return name, data, false, nil
	}

	b := src.Bounds()
	dstW := maxWidth
	dstH := int(float64(b.Dy()) * (float64(dstW) / float64(b.Dx())))
	if dstH < 1 {
		dstH = 1
	}

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	draw.BiLinear.Scale(dst, dst.Bounds(), src, b, draw.Over, nil)

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: quality}); err != nil {
		return name, data, false, nil
	}

	// Only use re-encoded image if it actually saves space.
	if buf.Len() >= len(data) {
		return name, data, false, nil
	}

	ext := path.Ext(name)
	outName := strings.TrimSuffix(name, ext) + ".jpg"
	return outName, buf.Bytes(), true, nil
}

func copyPagesDirect(ctx context.Context, srcPath string, info *ArchiveInfo, zw *zip.Writer, onPage func(int, int)) (int, int, error) {
	rc, err := rardecode.OpenReader(srcPath)
	if err != nil {
		return 0, 0, fmt.Errorf("open rar %s: %w", srcPath, err)
	}
	defer rc.Close()

	totalPages := len(info.Pages)
	written := 0
	for {
		if err := ctx.Err(); err != nil {
			return written, 0, err
		}
		hdr, err := rc.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return written, 0, fmt.Errorf("read rar %s: %w", srcPath, err)
		}
		if hdr.IsDir {
			continue
		}
		if _, ok := IsValidImageEntry(hdr.Name); !ok {
			continue
		}

		zh := &zip.FileHeader{
			Name:     hdr.Name,
			Method:   zip.Store,
			Modified: hdr.ModificationTime,
		}
		if zh.Modified.IsZero() {
			zh.Modified = time.Unix(0, info.ModTime)
		}
		w, err := zw.CreateHeader(zh)
		if err != nil {
			return written, 0, fmt.Errorf("create zip entry %s: %w", hdr.Name, err)
		}
		if _, err := io.Copy(w, rc); err != nil {
			return written, 0, fmt.Errorf("copy page %s: %w", hdr.Name, err)
		}
		written++
		if onPage != nil {
			onPage(written, totalPages)
		}
	}
	return written, 0, nil
}
