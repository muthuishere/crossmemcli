package crossmem

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"

	"github.com/muthuishere/crossmemcli/internal/budget"
)

// Config is the optional user override file. crossmem ships a candidate list
// per store for macOS, Linux, and Windows, but agent tools move their stores
// and people relocate them (a portable install, a synced drive, WSL). The
// config lets any store be repointed without a new release.
//
// Location: ~/.config/crossmemcli/config.json, or $CROSSMEM_CONFIG.
//
//	{
//	  "defaults": { "mode": "full", "limit": 5 },
//	  "stores": {
//	    "devin:sqlite-sessions": "%APPDATA%/devin/cli/sessions.db",
//	    "claude": ["D:/agents/.claude/projects"]
//	  },
//	  "extraStores": {
//	    "opencode": "~/work/opencode/opencode*.db"
//	  },
//	  "dumpDir": "~/.assets/convdump",
//	  "sync": { "remote": "hetzbox:companydata/convdump" },
//	  "memory": { "percent": 8 }
//	}
//
// Keys are "provider:kind" (see `crossmem scan` for every kind), or a bare
// "provider" which addresses that provider's primary store. Values are a
// string or a list of strings; ~, %VAR%, $VAR, and globs are all supported.
// "stores" replaces the built-in candidates for a store; "extraStores" keeps
// them and appends. Nothing here is read as a secret — paths only.
type Config struct {
	// Path is where the config was loaded from, or would be loaded from.
	Path string `json:"path"`
	// Defaults set what the CLI does when a flag is not given. A flag on the
	// command line always wins.
	Defaults Defaults `json:"defaults"`
	// Exists reports whether that file is present.
	Exists bool `json:"exists"`
	// Stores replaces the built-in candidates for a store, keyed by
	// "provider:kind" or a bare "provider".
	Stores map[string][]string `json:"stores,omitempty"`
	// ExtraStores appends to the built-in candidates, same key form.
	ExtraStores map[string][]string `json:"extraStores,omitempty"`
	// DumpDir is where `crossmem export` writes the portable dump and where
	// `crossmem sync` pushes from (or pulls into). Defaults to
	// ~/.assets/convdump.
	DumpDir string `json:"dumpDir,omitempty"`
	// Sync holds the rclone remote used by `crossmem sync`.
	Sync SyncConfig `json:"sync,omitempty"`
	// Memory limits how much RAM all crossmem processes use together.
	Memory MemoryConfig `json:"memory"`
	// Cache configures the search cache.
	Cache CacheConfig `json:"cache"`
}

// CacheConfig is the "cache" block of the config.
type CacheConfig struct {
	// Enabled turns the search cache off when false. Unset means on.
	Enabled *bool `json:"enabled,omitempty"`
	// MaxMB bounds its size, 16 to 65536. Zero means 1024.
	MaxMB int `json:"maxMB,omitempty"`
	// Note says why a value in the file was not used as written.
	Note string `json:"note,omitempty"`
}

const (
	defaultCacheMB = 1024
	minCacheMB     = 16
	maxCacheMB     = 64 << 10
)

func (c CacheConfig) on() bool { return c.Enabled == nil || *c.Enabled }

func (c CacheConfig) maxBytes() int64 {
	if c.MaxMB <= 0 {
		return defaultCacheMB << 20
	}
	return int64(min(max(c.MaxMB, minCacheMB), maxCacheMB)) << 20
}

// stricterCache combines two settings: off wins, and the smaller size.
func stricterCache(a, b CacheConfig) CacheConfig {
	if !b.on() {
		a.Enabled = b.Enabled
	}
	if b.MaxMB > 0 && (a.MaxMB <= 0 || b.MaxMB < a.MaxMB) {
		a.MaxMB = b.MaxMB
	}
	if a.Note == "" {
		a.Note = b.Note
	}
	return a
}

// parseCache never fails. A block it cannot read turns the cache off: the file
// may have meant to.
func parseCache(raw json.RawMessage) CacheConfig {
	if len(raw) == 0 {
		return CacheConfig{}
	}
	var c CacheConfig
	if err := json.Unmarshal(raw, &c); err != nil {
		off := false
		return CacheConfig{Enabled: &off, Note: "config cache block cannot be read; the search cache is off"}
	}
	c.Note = ""
	switch {
	case c.MaxMB < 0:
		c.MaxMB, c.Note = 0, fmt.Sprintf("config cache.maxMB is negative; using %d", defaultCacheMB)
	case c.MaxMB > 0 && c.MaxMB < minCacheMB:
		c.MaxMB, c.Note = minCacheMB, fmt.Sprintf("config cache.maxMB is too low; using %d", minCacheMB)
	}
	return c
}

// MemoryConfig is the "memory" block of the config.
type MemoryConfig struct {
	// Percent of physical RAM for all crossmem processes together, 1 to 20.
	// Zero means the default: 10 up to 16 GB of RAM, 5 above. Processes share
	// the lowest total among them.
	Percent float64 `json:"percent,omitempty"`
	// Note says why the value in the file was not used as written.
	Note string `json:"note,omitempty"`
}

// SetMemoryPercent writes memory.percent to the config file, keeping every
// other key, and returns what was stored. The value is checked the way a value
// read from the file is: out of range is clamped (and noted), and something that
// is not a positive number is refused.
func SetMemoryPercent(value string) (string, MemoryConfig, error) {
	memory := parseMemory(json.RawMessage(`{"percent":` + value + `}`))
	if memory.Percent == 0 {
		return ConfigPath(), memory, fmt.Errorf("memory.percent %q is not a positive number", value)
	}
	return ConfigPath(), memory, setConfigValue("memory", "percent", memory.Percent)
}

// SetCache writes cache.enabled ("true" or "false") or cache.maxMB to the
// config file, keeping every other key, and returns what was stored.
func SetCache(key, value string) (string, CacheConfig, error) {
	path := ConfigPath()
	switch key {
	case "enabled":
		on, err := strconv.ParseBool(value)
		if err != nil {
			return path, CacheConfig{}, fmt.Errorf("cache.enabled %q is not true or false", value)
		}
		return path, CacheConfig{Enabled: &on}, setConfigValue("cache", key, on)
	case "maxMB":
		n, err := strconv.Atoi(value)
		if err != nil || n <= 0 {
			return path, CacheConfig{}, fmt.Errorf("cache.maxMB %q is not a positive whole number", value)
		}
		stored := parseCache(json.RawMessage(`{"maxMB":` + strconv.Itoa(n) + `}`))
		return path, stored, setConfigValue("cache", key, stored.MaxMB)
	}
	return path, CacheConfig{}, fmt.Errorf("unknown setting cache.%s (want enabled or maxMB)", key)
}

// setConfigValue writes one key of one block of the config file.
func setConfigValue(section, key string, value any) error {
	path := ConfigPath()
	doc := map[string]json.RawMessage{}
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &doc); err != nil {
			return fmt.Errorf("%s is not valid JSON, so it was left alone: %w", path, err)
		}
	case !os.IsNotExist(err):
		return err
	}
	block := map[string]any{}
	_ = json.Unmarshal(doc[section], &block) // a block of the wrong shape is replaced
	if block == nil {
		block = map[string]any{}
	}
	block[key] = value
	if doc[section], err = json.Marshal(block); err != nil {
		return err
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(out, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// checkPercent brings a percent from code into range. NaN and values that are
// not positive are no setting at all.
func checkPercent(name string, v float64) MemoryConfig {
	switch {
	case !(v > 0):
		return MemoryConfig{Note: fmt.Sprintf("%s %g is not a positive number; using the default %g", name, v, budget.Default())}
	case v < budget.MinPercent:
		return MemoryConfig{Percent: budget.MinPercent, Note: fmt.Sprintf("%s %g is too low; using %d", name, v, budget.MinPercent)}
	case v > budget.MaxPercent:
		return MemoryConfig{Percent: budget.MaxPercent, Note: fmt.Sprintf("%s %g is too high; using %d", name, v, budget.MaxPercent)}
	}
	return MemoryConfig{Percent: v}
}

// lowerMemory combines two settings: the lower percent of those that set one,
// and both notes.
func lowerMemory(a, b MemoryConfig) MemoryConfig {
	// A percent of zero sets nothing.
	out := MemoryConfig{Percent: a.Percent, Note: a.Note}
	if b.Percent > 0 && (!(out.Percent > 0) || b.Percent < out.Percent) {
		out.Percent = b.Percent
	}
	if b.Note != "" && b.Note != a.Note {
		if out.Note != "" {
			out.Note += "; "
		}
		out.Note += b.Note
	}
	return out
}

// parseMemory never fails: a bad limit must not discard the rest of the file,
// and must not go unmentioned.
func parseMemory(raw json.RawMessage) MemoryConfig {
	if len(raw) == 0 {
		return MemoryConfig{}
	}
	var block struct {
		Percent *float64 `json:"percent"`
	}
	if err := json.Unmarshal(raw, &block); err != nil {
		return MemoryConfig{Note: fmt.Sprintf("config memory.percent is not a number; using the default %g", budget.Default())}
	}
	if block.Percent == nil {
		return MemoryConfig{}
	}
	v := *block.Percent
	switch {
	case v <= 0:
		return MemoryConfig{Note: fmt.Sprintf("config memory.percent %g is not positive; using the default %g", v, budget.Default())}
	case v < budget.MinPercent:
		return MemoryConfig{Percent: budget.MinPercent, Note: fmt.Sprintf("config memory.percent %g is too low; using %d", v, budget.MinPercent)}
	case v > budget.MaxPercent:
		return MemoryConfig{Percent: budget.MaxPercent, Note: fmt.Sprintf("config memory.percent %g is too high; using %d", v, budget.MaxPercent)}
	}
	return MemoryConfig{Percent: v}
}

// SyncConfig configures `crossmem sync`, which pushes the dump directory to an
// rclone remote with `rclone copy` (or `rclone sync` with --prune).
type SyncConfig struct {
	// Remote is the rclone destination, e.g. "hetzbox:companydata/convdump".
	Remote string `json:"remote,omitempty"`
}

// Defaults is the "how should crossmem behave for me" half of the config.
// Excerpt size is the setting people actually have a standing preference
// about: some always want the compact summary, others always want the full
// transcript, and re-typing --full on every call is friction.
type Defaults struct {
	// Mode is "summary" or "full". Empty means summary.
	Mode string `json:"mode,omitempty"`
	// Limit is the default session count for list/load/update. Zero means the
	// per-command built-in default.
	Limit int `json:"limit,omitempty"`
}

// Bundle excerpt sizes, as named in the config file's defaults.mode and by
// `crossmem load --mode`.
const (
	ModeSummary = "summary"
	ModeFull    = "full"
)

// Full reports whether the configured default asks for full excerpts.
func (d Defaults) Full() bool { return d.Mode == ModeFull }

// configFile is the on-disk shape; pathList accepts a string or a list.
type configFile struct {
	Defaults    Defaults            `json:"defaults"`
	Stores      map[string]pathList `json:"stores"`
	ExtraStores map[string]pathList `json:"extraStores"`
	DumpDir     string              `json:"dumpDir"`
	Sync        SyncConfig          `json:"sync"`
	Memory      json.RawMessage     `json:"memory"`
	Cache       json.RawMessage     `json:"cache"`
}

type pathList []string

func (p *pathList) UnmarshalJSON(data []byte) error {
	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		*p = pathList{single}
		return nil
	}
	var many []string
	if err := json.Unmarshal(data, &many); err != nil {
		return fmt.Errorf("expected a path string or a list of path strings")
	}
	*p = many
	return nil
}

// ConfigPath returns the config file location for this machine.
func ConfigPath() string {
	if override := os.Getenv("CROSSMEM_CONFIG"); override != "" {
		return expandPath(override)
	}
	return filepath.Join(homeDir(), ".config", "crossmemcli", "config.json")
}

// LoadConfig reads the user config. A missing file is not an error — it yields
// an empty config, which is the default state on every machine.
func LoadConfig() (Config, error) {
	path := ConfigPath()
	config := Config{Path: path}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return config, nil
		}
		return config, fmt.Errorf("read %s: %w", path, err)
	}
	config.Exists = true

	var file configFile
	if err := json.Unmarshal(data, &file); err != nil {
		return config, fmt.Errorf("parse %s: %w", path, err)
	}
	config.Defaults = file.Defaults
	config.Stores = toStringMap(file.Stores)
	config.ExtraStores = toStringMap(file.ExtraStores)
	config.DumpDir = file.DumpDir
	config.Sync = file.Sync
	config.Memory = parseMemory(file.Memory)
	config.Cache = parseCache(file.Cache)
	if err := config.validate(); err != nil {
		return config, fmt.Errorf("%s: %w", path, err)
	}
	return config, nil
}

func toStringMap(in map[string]pathList) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string, len(in))
	for key, value := range in {
		out[key] = []string(value)
	}
	return out
}

// validate rejects keys that address no known store, so a typo surfaces as an
// error instead of silently doing nothing.
func (c Config) validate() error {
	switch c.Defaults.Mode {
	case "", ModeSummary, ModeFull:
	default:
		return fmt.Errorf("defaults.mode is %q, want %q or %q", c.Defaults.Mode, ModeSummary, ModeFull)
	}
	if c.Defaults.Limit < 0 {
		return fmt.Errorf("defaults.limit is %d, want a positive number", c.Defaults.Limit)
	}
	for _, section := range []map[string][]string{c.Stores, c.ExtraStores} {
		for key := range section {
			if !knownStoreKey(key) {
				return fmt.Errorf("unknown store key %q (valid keys: %v)", key, StoreKeys())
			}
		}
	}
	return nil
}

func knownStoreKey(key string) bool {
	for _, def := range storeDefinitions {
		if key == def.Provider+":"+def.Kind {
			return true
		}
		if def.Primary && key == def.Provider {
			return true
		}
	}
	return false
}

// StoreKeys lists every key accepted in the config, for help and error text.
func StoreKeys() []string {
	var keys []string
	for _, def := range storeDefinitions {
		keys = append(keys, def.Provider+":"+def.Kind)
		if def.Primary {
			keys = append(keys, def.Provider)
		}
	}
	sort.Strings(keys)
	return keys
}

// candidatesFor applies this config to one store definition.
func (c Config) candidatesFor(def storeDefinition) []string {
	candidates := def.Paths
	if override, ok := lookupStore(c.Stores, def); ok {
		candidates = override
	}
	if extra, ok := lookupStore(c.ExtraStores, def); ok {
		candidates = append(append([]string{}, candidates...), extra...)
	}
	return candidates
}

// lookupStore prefers the exact "provider:kind" key; a bare "provider" key
// applies only to that provider's primary store, so overriding "devin" cannot
// accidentally repoint the Devin log directory at a database file.
func lookupStore(section map[string][]string, def storeDefinition) ([]string, bool) {
	if len(section) == 0 {
		return nil, false
	}
	if value, ok := section[def.Provider+":"+def.Kind]; ok {
		return value, true
	}
	if def.Primary {
		if value, ok := section[def.Provider]; ok {
			return value, true
		}
	}
	return nil, false
}

// StoreCandidate reports the effective candidate paths for one store and which
// of them exist, for `crossmem config`.
type StoreCandidate struct {
	Provider string   `json:"provider"`
	Kind     string   `json:"kind"`
	Key      string   `json:"key"`
	Sources  []string `json:"candidates"`
	Resolved []string `json:"resolved"`
}

// effectiveStores describes how every store resolves on this machine, after
// the user config is applied.
func (c *Client) effectiveStores() []StoreCandidate {
	out := make([]StoreCandidate, 0, len(storeDefinitions))
	for _, def := range storeDefinitions {
		out = append(out, StoreCandidate{
			Provider: def.Provider,
			Kind:     def.Kind,
			Key:      def.Provider + ":" + def.Kind,
			Sources:  c.config.candidatesFor(def),
			Resolved: c.storePaths(def.Provider, def.Kind),
		})
	}
	return out
}

// configTemplate keeps its guidance in a top-level "readme" key, which the
// parser ignores, so the file stays valid JSON and passes validation as-is.
// userDefaults exposes the configured defaults to the CLI layer.
func (c *Client) userDefaults() Defaults { return c.config.Defaults }

const configTemplate = `{
  "readme": [
    "crossmem store overrides. Keys are provider:kind (run 'crossmem config' for the full list) or a bare provider for its primary store.",
    "Values are a path string or a list of them; ~, %VAR%, $VAR and * globs are all expanded. A path whose env var is unset on this machine is skipped.",
    "'stores' replaces the built-in locations for a store; 'extraStores' keeps them and adds more.",
    "'defaults' sets what happens with no flags: mode is 'summary' or 'full', limit is a session count.",
    "'dumpDir' sets where 'crossmem export' writes and 'crossmem sync' pushes from (default ~/.assets/convdump).",
    "'sync.remote' is the rclone destination for 'crossmem sync', e.g. 'hetzbox:companydata/convdump'.",
    "'memory.percent' is the share of RAM all crossmem processes use together, 1 to 20 (unset: 10 up to 16 GB of RAM, 5 above).",
    "'cache.enabled' false turns the search cache off; 'cache.maxMB' bounds its size (default 1024)."
  ],
  "defaults": {
    "mode": "summary"
  },
  "stores": {
  },
  "extraStores": {
  },
  "dumpDir": "",
  "sync": {
    "remote": ""
  },
  "memory": {},
  "cache": {}
}
`

// InitConfig writes a commented template config if none exists yet.
func InitConfig() (string, bool, error) {
	path := ConfigPath()
	if _, err := os.Stat(path); err == nil {
		return path, false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return path, false, err
	}
	if err := os.WriteFile(path, []byte(configTemplate), 0o644); err != nil {
		return path, false, err
	}
	return path, true, nil
}
