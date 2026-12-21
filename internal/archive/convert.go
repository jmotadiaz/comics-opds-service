package archive

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nwaples/rardecode/v2"
)

// ConvertOptions controls CBR-to-CBZ conversion behavior.
type ConvertOptions struct {
	DryRun          bool   // Report what would be converted without writing or deleting files
	DeleteOriginal  bool   // Remove the source .cbr after verifying the new .cbz
	BackupDir       string // Subdirectory in the same folder where originals are moved (e.g. "bk") when DeleteOriginal is false
	IncludeNonSolid bool   // Convert all RAR archives, not just solid ones
	Overwrite       bool   // Overwrite destination .cbz if it already exists
}

// ConvertResult summarizes the outcome for a single archive.
type ConvertResult struct {
	SourcePath string
	DestPath   string
	BackupPath string
	Skipped    bool
	SkipReason string
	Pages      int
	Solid      bool
}

// ConvertToCBZ converts a RAR comic archive into a STORE-mode CBZ (no pointless JPEG recompression)
// for instant O(1) random-access streaming on Raspberry Pi.
func ConvertToCBZ(srcPath string, opts ConvertOptions) (*ConvertResult, error) {
	info, err := Inspect(srcPath)
	if err != nil {
		return nil, err
	}

	res := &ConvertResult{
		SourcePath: srcPath,
		Pages:      len(info.Pages),
		Solid:      info.Solid,
	}

	if info.Format != FormatRAR {
		res.Skipped = true
		res.SkipReason = "already ZIP"
		return res, nil
	}
	if !info.Solid && !opts.IncludeNonSolid {
		res.Skipped = true
		res.SkipReason = "non-solid RAR"
		return res, nil
	}
	if len(info.Pages) == 0 {
		res.Skipped = true
		res.SkipReason = "no image pages"
		return res, nil
	}

	ext := filepath.Ext(srcPath)
	destPath := strings.TrimSuffix(srcPath, ext) + ".cbz"
	res.DestPath = destPath

	if !opts.Overwrite {
		if _, err := os.Stat(destPath); err == nil {
			res.Skipped = true
			res.SkipReason = "destination .cbz already exists"
			return res, nil
		}
	}

	if opts.DryRun {
		if !opts.DeleteOriginal && opts.BackupDir != "" && srcPath != destPath {
			res.BackupPath = filepath.Join(filepath.Dir(srcPath), opts.BackupDir, filepath.Base(srcPath))
		}
		return res, nil
	}

	// Build destination CBZ atomically in the same directory using zip.Store (fast, zero CPU waste on JPEGs).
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
	rc, err := rardecode.OpenReader(srcPath)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("open rar %s: %w", srcPath, err)
	}

	writtenPages := 0
	for {
		hdr, err := rc.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = rc.Close()
			cleanup()
			return nil, fmt.Errorf("read rar %s: %w", srcPath, err)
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
			_ = rc.Close()
			cleanup()
			return nil, fmt.Errorf("create zip entry %s: %w", hdr.Name, err)
		}
		if _, err := io.Copy(w, rc); err != nil {
			_ = rc.Close()
			cleanup()
			return nil, fmt.Errorf("copy page %s: %w", hdr.Name, err)
		}
		writtenPages++
	}
	_ = rc.Close()

	if err := zw.Close(); err != nil {
		cleanup()
		return nil, fmt.Errorf("finalize zip: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpName)
		return nil, fmt.Errorf("close temp cbz: %w", err)
	}

	// Verify the generated CBZ before committing or deleting the original.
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
	_ = os.Chmod(tmpName, 0o644)

	if err := os.Rename(tmpName, destPath); err != nil {
		_ = os.Remove(tmpName)
		return nil, fmt.Errorf("rename %s -> %s: %w", tmpName, destPath, err)
	}

	if srcPath != destPath {
		if opts.DeleteOriginal {
			if err := os.Remove(srcPath); err != nil {
				return res, fmt.Errorf("converted ok, but failed to delete original %s: %w", srcPath, err)
			}
		} else if opts.BackupDir != "" {
			bkDir := filepath.Join(dir, opts.BackupDir)
			if err := os.MkdirAll(bkDir, 0o755); err != nil {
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
