package cache

import (
	"container/list"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"comic-opds/internal/archive"
)

// MetadataStats reports lazy metadata cache counters.
type MetadataStats struct {
	Items    int
	MaxItems int
	Hits     uint64
	Misses   uint64
}

type metaEntry struct {
	Path string               `json:"path"`
	Info *archive.ArchiveInfo `json:"info"`
}

type inflightMeta struct {
	done chan struct{}
	info *archive.ArchiveInfo
	err  error
}

// MetadataCache is a lazy, bounded RAM LRU cache of comic headers (page count, format, solid flag)
// keyed by file path and validated against (mtime, size). Optional lightweight disk snapshot
// preserves warmed folders across restarts without any background catalog scanner.
type MetadataCache struct {
	mu          sync.Mutex
	maxItems    int
	persistPath string
	persist     bool
	lru         *list.List
	items       map[string]*list.Element
	inflight    map[string]*inflightMeta
	dirty       bool
	hits        atomic.Uint64
	misses      atomic.Uint64
	stopCh      chan struct{}
	wg          sync.WaitGroup
}

// NewMetadataCache initializes the lazy metadata cache and loads any persisted snapshot.
func NewMetadataCache(persistPath string, maxItems int, persist bool) *MetadataCache {
	if maxItems <= 0 {
		maxItems = 5000
	}
	mc := &MetadataCache{
		maxItems:    maxItems,
		persistPath: persistPath,
		persist:     persist,
		lru:         list.New(),
		items:       make(map[string]*list.Element, 256),
		inflight:    make(map[string]*inflightMeta),
		stopCh:      make(chan struct{}),
	}
	if persist && persistPath != "" {
		mc.loadSnapshot()
		mc.wg.Add(1)
		go mc.flushLoop()
	}
	return mc
}

// UpdateConfig adjusts runtime cache limits.
func (c *MetadataCache) UpdateConfig(maxItems int, persist bool) {
	c.mu.Lock()
	if maxItems > 0 {
		c.maxItems = maxItems
	}
	c.persist = persist
	c.evictUnlocked()
	c.mu.Unlock()
}

// Close flushes dirty metadata to disk and stops background persistence.
func (c *MetadataCache) Close() {
	select {
	case <-c.stopCh:
	default:
		close(c.stopCh)
	}
	c.wg.Wait()
	_ = c.Flush()
}

// Get returns cached ArchiveInfo if (mtime, size) still match, otherwise inspects headers lazily.
func (c *MetadataCache) Get(filePath string) (*archive.ArchiveInfo, error) {
	st, err := os.Stat(filePath)
	if err != nil {
		return nil, err
	}
	return c.GetWithStat(filePath, st.ModTime().UnixNano(), st.Size())
}

// GetWithStat avoids an extra os.Stat when caller already has FileInfo.
func (c *MetadataCache) GetWithStat(filePath string, modTime, fileSize int64) (*archive.ArchiveInfo, error) {
	c.mu.Lock()
	if el, ok := c.items[filePath]; ok {
		entry := el.Value.(*metaEntry)
		if entry.Info.ModTime == modTime && entry.Info.FileSize == fileSize {
			c.lru.MoveToFront(el)
			info := entry.Info
			c.mu.Unlock()
			c.hits.Add(1)
			return info, nil
		}
		// Stale entry: file changed on disk.
		c.lru.Remove(el)
		delete(c.items, filePath)
		c.dirty = true
	}

	if call, ok := c.inflight[filePath]; ok {
		c.mu.Unlock()
		<-call.done
		return call.info, call.err
	}
	call := &inflightMeta{done: make(chan struct{})}
	c.inflight[filePath] = call
	c.mu.Unlock()

	c.misses.Add(1)
	info, err := archive.Inspect(filePath)

	c.mu.Lock()
	call.info = info
	call.err = err
	close(call.done)
	delete(c.inflight, filePath)

	if err == nil && info != nil {
		if existing, ok := c.items[filePath]; ok {
			existing.Value.(*metaEntry).Info = info
			c.lru.MoveToFront(existing)
		} else {
			el := c.lru.PushFront(&metaEntry{Path: filePath, Info: info})
			c.items[filePath] = el
			c.evictUnlocked()
		}
		c.dirty = true
	}
	c.mu.Unlock()

	return info, err
}

func (c *MetadataCache) evictUnlocked() {
	for c.lru.Len() > c.maxItems {
		back := c.lru.Back()
		if back == nil {
			break
		}
		entry := back.Value.(*metaEntry)
		c.lru.Remove(back)
		delete(c.items, entry.Path)
		c.dirty = true
	}
}

// Stats returns cache counters.
func (c *MetadataCache) Stats() MetadataStats {
	c.mu.Lock()
	items := c.lru.Len()
	maxItems := c.maxItems
	c.mu.Unlock()
	return MetadataStats{
		Items:    items,
		MaxItems: maxItems,
		Hits:     c.hits.Load(),
		Misses:   c.misses.Load(),
	}
}

// Purge clears all in-memory metadata and removes the snapshot file.
func (c *MetadataCache) Purge() error {
	c.mu.Lock()
	c.lru.Init()
	clear(c.items)
	c.dirty = false
	persistPath := c.persistPath
	c.mu.Unlock()

	c.hits.Store(0)
	c.misses.Store(0)
	if persistPath != "" {
		if err := os.Remove(persistPath); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// Flush writes dirty metadata entries atomically to disk if persistence is enabled.
func (c *MetadataCache) Flush() error {
	c.mu.Lock()
	if !c.persist || !c.dirty || c.persistPath == "" {
		c.mu.Unlock()
		return nil
	}
	snapshot := make([]metaEntry, 0, c.lru.Len())
	for el := c.lru.Front(); el != nil; el = el.Next() {
		entry := el.Value.(*metaEntry)
		snapshot = append(snapshot, *entry)
	}
	c.dirty = false
	persistPath := c.persistPath
	c.mu.Unlock()

	data, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	dir := filepath.Dir(persistPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".meta-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, persistPath); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("replace metadata snapshot: %w", err)
	}
	return nil
}

func (c *MetadataCache) loadSnapshot() {
	data, err := os.ReadFile(c.persistPath)
	if err != nil {
		return
	}
	var snapshot []metaEntry
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// Insert in reverse so most-recent stays at front of LRU.
	for i := len(snapshot) - 1; i >= 0; i-- {
		item := snapshot[i]
		if item.Path == "" || item.Info == nil {
			continue
		}
		if _, dup := c.items[item.Path]; dup {
			continue
		}
		entry := &metaEntry{Path: item.Path, Info: item.Info}
		el := c.lru.PushFront(entry)
		c.items[item.Path] = el
	}
	c.evictUnlocked()
}

func (c *MetadataCache) flushLoop() {
	defer c.wg.Done()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			_ = c.Flush()
		case <-c.stopCh:
			return
		}
	}
}
