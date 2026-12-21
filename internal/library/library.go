package library

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"comic-opds/internal/archive"
	"comic-opds/internal/config"
)

var (
	ErrInvalidID    = errors.New("invalid resource id")
	ErrRootNotFound = errors.New("library root not found")
	ErrPathEscape   = errors.New("path escapes configured root")
)

// ResolvedPath represents a validated filesystem path inside a configured Root.
type ResolvedPath struct {
	ID       string
	RootName string
	RelPath  string // slash-separated relative path ("" for root dir)
	FullPath string
	Info     os.FileInfo
}

// Entry represents a folder or comic inside a directory listing.
type Entry struct {
	ID      string
	Name    string
	Title   string
	Full    string
	IsDir   bool
	Size    int64
	ModTime time.Time
}

// EncodeID encodes (rootName, relSlashPath) as a stateless URL-safe Base64 token.
func EncodeID(rootName, relPath string) string {
	cleanRel := cleanRelSlash(relPath)
	raw := rootName + "\x00" + cleanRel
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// DecodeID decodes a stateless Base64URL token back into (rootName, relSlashPath).
func DecodeID(id string) (string, string, error) {
	if id == "" {
		return "", "", ErrInvalidID
	}
	raw, err := base64.RawURLEncoding.DecodeString(id)
	if err != nil {
		return "", "", ErrInvalidID
	}
	parts := strings.SplitN(string(raw), "\x00", 2)
	if len(parts) != 2 || parts[0] == "" {
		return "", "", ErrInvalidID
	}
	rel := parts[1]
	if strings.ContainsRune(rel, '\x00') {
		return "", "", ErrInvalidID
	}
	return parts[0], rel, nil
}

// Resolve validates an encoded ID against the configured roots and prevents path traversal.
func Resolve(roots []config.Root, id string) (*ResolvedPath, error) {
	rootName, rawRel, err := DecodeID(id)
	if err != nil {
		return nil, err
	}

	var matched *config.Root
	for i := range roots {
		if roots[i].Name == rootName {
			matched = &roots[i]
			break
		}
	}
	if matched == nil {
		return nil, ErrRootNotFound
	}

	cleanRoot := filepath.Clean(matched.Path)
	// Reject explicit traversal segments or absolute relative paths before joining.
	if rawRel != "" {
		if strings.HasPrefix(rawRel, "/") || strings.HasPrefix(rawRel, "\\") {
			return nil, ErrPathEscape
		}
		for _, seg := range strings.Split(strings.ReplaceAll(rawRel, "\\", "/"), "/") {
			if seg == ".." {
				return nil, ErrPathEscape
			}
		}
	}

	fullPath := cleanRoot
	cleanRel := cleanRelSlash(rawRel)
	if cleanRel != "" {
		fullPath = filepath.Join(cleanRoot, filepath.FromSlash(cleanRel))
	}

	// Verify strict containment inside cleanRoot.
	relCheck, err := filepath.Rel(cleanRoot, fullPath)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) || filepath.IsAbs(relCheck) {
		return nil, ErrPathEscape
	}

	st, err := os.Stat(fullPath)
	if err != nil {
		return nil, err
	}

	return &ResolvedPath{
		ID:       EncodeID(rootName, cleanRel),
		RootName: rootName,
		RelPath:  cleanRel,
		FullPath: fullPath,
		Info:     st,
	}, nil
}

// ListDir reads a single directory directly from the filesystem (no recursion),
// returning folders first and comics second, both naturally sorted.
func ListDir(rp *ResolvedPath) (folders []Entry, comics []Entry, err error) {
	if !rp.Info.IsDir() {
		return nil, nil, fmt.Errorf("%s is not a directory", rp.FullPath)
	}

	dirEntries, err := os.ReadDir(rp.FullPath)
	if err != nil {
		return nil, nil, err
	}

	for _, de := range dirEntries {
		name := de.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}

		full := filepath.Join(rp.FullPath, name)
		st, err := os.Stat(full) // follows symlinks cleanly
		if err != nil {
			continue
		}

		childRel := name
		if rp.RelPath != "" {
			childRel = rp.RelPath + "/" + name
		}
		id := EncodeID(rp.RootName, childRel)

		if st.IsDir() {
			folders = append(folders, Entry{
				ID:      id,
				Name:    name,
				Title:   name,
				Full:    full,
				IsDir:   true,
				ModTime: st.ModTime(),
			})
			continue
		}

		if archive.IsComicExtension(name) {
			title := strings.TrimSuffix(name, filepath.Ext(name))
			comics = append(comics, Entry{
				ID:      id,
				Name:    name,
				Title:   title,
				Full:    full,
				IsDir:   false,
				Size:    st.Size(),
				ModTime: st.ModTime(),
			})
		}
	}

	sort.Slice(folders, func(i, j int) bool {
		return archive.NaturalLess(folders[i].Name, folders[j].Name)
	})
	sort.Slice(comics, func(i, j int) bool {
		return archive.NaturalLess(comics[i].Name, comics[j].Name)
	})
	return folders, comics, nil
}

func cleanRelSlash(rel string) string {
	if rel == "" || rel == "." {
		return ""
	}
	cleaned := path.Clean("/" + strings.ReplaceAll(rel, "\\", "/"))
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "." {
		return ""
	}
	return cleaned
}
