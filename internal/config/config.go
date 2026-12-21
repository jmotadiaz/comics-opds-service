package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/pelletier/go-toml/v2"
)

// Root defines a filesystem root directory exposed in OPDS.
type Root struct {
	Name string `toml:"name"`
	Path string `toml:"path"`
}

// OPDSConfig configures the OPDS server and reader credentials.
type OPDSConfig struct {
	Listen       string `toml:"listen"`
	Title        string `toml:"title"`
	PageSize     int    `toml:"page_size"`
	AuthEnabled  bool   `toml:"auth_enabled"`
	Username     string `toml:"username"`
	PasswordHash string `toml:"password_hash"`
	CertFile     string `toml:"cert_file,omitempty"`
	KeyFile      string `toml:"key_file,omitempty"`
}

// AdminConfig configures the minimal web administration UI.
type AdminConfig struct {
	Listen       string `toml:"listen"`
	Username     string `toml:"username"`
	PasswordHash string `toml:"password_hash"`
	CertFile     string `toml:"cert_file,omitempty"`
	KeyFile      string `toml:"key_file,omitempty"`
}

// CacheConfig bounds RAM and disk usage for lazy caches.
type CacheConfig struct {
	Dir               string `toml:"dir"`
	ThumbWidth        int    `toml:"thumb_width"`
	ThumbQuality      int    `toml:"thumb_quality"`
	MaxThumbMB        int64  `toml:"max_thumb_mb"`
	MaxScratchMB      int64  `toml:"max_scratch_mb"`
	MaxMetadataItems  int    `toml:"max_metadata_items"`
	MaxOpenArchives   int    `toml:"max_open_archives"`
	PersistMetadata   bool   `toml:"persist_metadata"`
}

// Config is the complete application configuration persisted in config.toml.
type Config struct {
	OPDS  OPDSConfig  `toml:"opds"`
	Admin AdminConfig `toml:"admin"`
	Cache CacheConfig `toml:"cache"`
	Roots []Root      `toml:"roots"`
}

// Default returns sensible Raspberry Pi 4 defaults.
func Default() Config {
	return Config{
		OPDS: OPDSConfig{
			Listen:      "127.0.0.1:8090",
			Title:       "Comics",
			PageSize:    50,
			AuthEnabled: true,
			Username:    "reader",
		},
		Admin: AdminConfig{
			Listen:   "127.0.0.1:8091",
			Username: "admin",
		},
		Cache: CacheConfig{
			Dir:              "/var/cache/comic-opds",
			ThumbWidth:       320,
			ThumbQuality:     80,
			MaxThumbMB:       256,
			MaxScratchMB:     512,
			MaxMetadataItems: 5000,
			MaxOpenArchives:  8,
			PersistMetadata:  true,
		},
		Roots: []Root{},
	}
}

// ApplyDefaults fills zero-valued fields with sensible defaults.
func (c *Config) ApplyDefaults() {
	def := Default()
	if strings.TrimSpace(c.OPDS.Listen) == "" {
		c.OPDS.Listen = def.OPDS.Listen
	}
	if strings.TrimSpace(c.OPDS.Title) == "" {
		c.OPDS.Title = def.OPDS.Title
	}
	if c.OPDS.PageSize <= 0 {
		c.OPDS.PageSize = def.OPDS.PageSize
	}
	if c.OPDS.PageSize > 500 {
		c.OPDS.PageSize = 500
	}
	if strings.TrimSpace(c.OPDS.Username) == "" {
		c.OPDS.Username = def.OPDS.Username
	}
	if strings.TrimSpace(c.Admin.Listen) == "" {
		c.Admin.Listen = def.Admin.Listen
	}
	if strings.TrimSpace(c.Admin.Username) == "" {
		c.Admin.Username = def.Admin.Username
	}
	if strings.TrimSpace(c.Cache.Dir) == "" {
		c.Cache.Dir = def.Cache.Dir
	}
	if c.Cache.ThumbWidth <= 0 {
		c.Cache.ThumbWidth = def.Cache.ThumbWidth
	}
	if c.Cache.ThumbWidth > 1200 {
		c.Cache.ThumbWidth = 1200
	}
	if c.Cache.ThumbQuality <= 0 || c.Cache.ThumbQuality > 100 {
		c.Cache.ThumbQuality = def.Cache.ThumbQuality
	}
	if c.Cache.MaxThumbMB <= 0 {
		c.Cache.MaxThumbMB = def.Cache.MaxThumbMB
	}
	if c.Cache.MaxScratchMB <= 0 {
		c.Cache.MaxScratchMB = def.Cache.MaxScratchMB
	}
	if c.Cache.MaxMetadataItems <= 0 {
		c.Cache.MaxMetadataItems = def.Cache.MaxMetadataItems
	}
	if c.Cache.MaxOpenArchives <= 0 {
		c.Cache.MaxOpenArchives = def.Cache.MaxOpenArchives
	}
}

// Validate checks configuration invariants.
func (c *Config) Validate() error {
	seenNames := make(map[string]struct{}, len(c.Roots))
	for i := range c.Roots {
		name := strings.TrimSpace(c.Roots[i].Name)
		path := strings.TrimSpace(c.Roots[i].Path)
		if name == "" {
			return fmt.Errorf("root #%d: name cannot be empty", i+1)
		}
		if strings.ContainsRune(name, '\x00') {
			return fmt.Errorf("root %q: invalid character in name", name)
		}
		if _, dup := seenNames[name]; dup {
			return fmt.Errorf("duplicate root name %q", name)
		}
		seenNames[name] = struct{}{}
		if path == "" {
			return fmt.Errorf("root %q: path cannot be empty", name)
		}
		if !filepath.IsAbs(path) {
			return fmt.Errorf("root %q: path %q must be absolute", name, path)
		}
		c.Roots[i].Name = name
		c.Roots[i].Path = filepath.Clean(path)
	}
	return nil
}

// Clone returns a deep copy of Config.
func (c Config) Clone() Config {
	out := c
	if c.Roots != nil {
		out.Roots = make([]Root, len(c.Roots))
		copy(out.Roots, c.Roots)
	}
	return out
}

// Load reads and validates a TOML config file from disk.
func Load(path string) (Config, error) {
	cfg := Default()
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse config %s: %w", path, err)
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return cfg, fmt.Errorf("invalid config %s: %w", path, err)
	}
	return cfg, nil
}

// SaveAtomic writes the configuration atomically with 0600 permissions.
func SaveAtomic(path string, cfg Config) error {
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return err
	}

	data, err := toml.Marshal(&cfg)
	if err != nil {
		return fmt.Errorf("encode config: %w", err)
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create config dir %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".config-*.toml.tmp")
	if err != nil {
		return fmt.Errorf("create temp config: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return fmt.Errorf("chmod temp config: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync temp config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close temp config: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("replace config %s: %w", path, err)
	}
	return nil
}

// Manager provides thread-safe read and atomic update/save of live Config.
type Manager struct {
	mu       sync.RWMutex
	path     string
	cfg      Config
	onChange []func(Config)
}

// NewManager creates a Manager backed by path with an initial Config.
func NewManager(path string, cfg Config) *Manager {
	cfg.ApplyDefaults()
	return &Manager{
		path: path,
		cfg:  cfg.Clone(),
	}
}

// LoadManager loads config from path. If the file does not exist and allowMissing is true,
// it initializes a Manager with defaults without creating the file yet.
func LoadManager(path string, allowMissing bool) (*Manager, error) {
	cfg, err := Load(path)
	if err != nil {
		if allowMissing && errors.Is(err, os.ErrNotExist) {
			return NewManager(path, Default()), nil
		}
		return nil, err
	}
	return NewManager(path, cfg), nil
}

// Path returns the backing config file path.
func (m *Manager) Path() string {
	return m.path
}

// Get returns a safe copy of the current configuration.
func (m *Manager) Get() Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg.Clone()
}

// OnChange registers a callback invoked after Update succeeds.
func (m *Manager) OnChange(fn func(Config)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onChange = append(m.onChange, fn)
}

// Update mutates a copy of the config, persists it atomically to disk, and notifies listeners.
func (m *Manager) Update(mutate func(*Config) error) error {
	m.mu.Lock()
	next := m.cfg.Clone()
	if err := mutate(&next); err != nil {
		m.mu.Unlock()
		return err
	}
	next.ApplyDefaults()
	if err := next.Validate(); err != nil {
		m.mu.Unlock()
		return err
	}
	if err := SaveAtomic(m.path, next); err != nil {
		m.mu.Unlock()
		return err
	}
	m.cfg = next.Clone()
	callbacks := make([]func(Config), len(m.onChange))
	copy(callbacks, m.onChange)
	m.mu.Unlock()

	for _, fn := range callbacks {
		fn(next.Clone())
	}
	return nil
}
