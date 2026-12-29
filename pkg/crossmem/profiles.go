package crossmem

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// An agent tool can run with several profiles: Claude Code with a different
// $CLAUDE_CONFIG_DIR per account (~/.claude, ~/.claude-work, ~/.claude-personal),
// Codex with several $CODEX_HOME dirs. Each profile is a separate session
// store. The built-in candidates only know the default locations, so profiles
// are found by scanning the home directory, and recorded in the global config
// ("extraStores") by Init so they are visible, editable and permanent.

// profileSpec names the home-directory prefix a tool's profiles use and the
// store inside each profile.
type profileSpec struct {
	Provider string
	Prefix   string
	Subdir   string
	Kind     string
}

var profileSpecs = []profileSpec{
	{"claude", ".claude", "projects", "jsonl-projects"},
	{"codex", ".codex", "sessions", "jsonl-sessions"},
	{"karya", ".karya", "projects", "jsonl-projects"},
	{"karya", ".karya", "sessions", "jsonl-sessions"},
}

// Profile is one session store found by scanning for agent profiles.
type Profile struct {
	Provider string `json:"provider"`
	Kind     string `json:"kind"`
	// Key is the config key it is recorded under: provider:kind.
	Key string `json:"key"`
	// Path is the store directory, with the home directory written as ~.
	Path string `json:"path"`
	// Registered is true when crossmem already reads this store, from its
	// built-in locations or from the config.
	Registered bool `json:"registered"`
}

// DiscoverProfiles scans the home directory for agent profiles. Directories
// that resolve to the same real path (the ~/.claude-work -> ~/.claude
// symlink pattern) are reported once.
func (c *Client) DiscoverProfiles() []Profile {
	home := homeDir()
	entries, err := os.ReadDir(home)
	if err != nil {
		return nil
	}
	known := map[string]bool{}
	for _, def := range storeDefinitions {
		for _, p := range c.storePaths(def.Provider, def.Kind) {
			known[def.Provider+"|"+def.Kind+"|"+p] = true
		}
	}
	seen := map[string]bool{}
	var out []Profile
	for _, e := range entries {
		name := e.Name()
		for _, spec := range profileSpecs {
			if !strings.HasPrefix(name, spec.Prefix) {
				continue
			}
			dir := filepath.Join(home, name)
			if info, err := os.Stat(dir); err != nil || !info.IsDir() {
				continue
			}
			store := filepath.Join(dir, spec.Subdir)
			real, err := filepath.EvalSymlinks(store)
			if err != nil {
				continue
			}
			if info, err := os.Stat(real); err != nil || !info.IsDir() {
				continue
			}
			id := spec.Provider + "|" + spec.Kind + "|" + real
			if seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, Profile{
				Provider:   spec.Provider,
				Kind:       spec.Kind,
				Key:        spec.Provider + ":" + spec.Kind,
				Path:       tildePath(real, home),
				Registered: known[id],
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Key != out[j].Key {
			return out[i].Key < out[j].Key
		}
		return out[i].Path < out[j].Path
	})
	return out
}

func tildePath(path, home string) string {
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	if rel, err := filepath.Rel(home, path); err == nil && !strings.HasPrefix(rel, "..") {
		return "~/" + filepath.ToSlash(rel)
	}
	return path
}

// InitOptions configures InitProfiles.
type InitOptions struct {
	// DryRun reports what would be written without touching the config.
	DryRun bool
	// Add registers extra stores by hand: key (provider or provider:kind) to
	// paths, for a profile that does not live under the home directory.
	Add map[string][]string
}

// InitResult reports what Init did.
type InitResult struct {
	Config string    `json:"config"`
	Wrote  bool      `json:"wrote"`
	Added  []Profile `json:"added"`
	// Already are discovered profiles that were registered before this run.
	Already []Profile `json:"already"`
}

// InitProfiles scans for agent profiles and records the unregistered ones in
// the global config's "extraStores", keeping everything else in the file.
func InitProfiles(opts InitOptions) (InitResult, error) {
	c := defaultClient()
	path := ConfigPath()
	res := InitResult{Config: path}

	raw := map[string]any{}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &raw); err != nil {
			return res, fmt.Errorf("parse %s: %w", path, err)
		}
	} else if !os.IsNotExist(err) {
		return res, err
	} else if err := json.Unmarshal([]byte(configTemplate), &raw); err != nil {
		return res, err
	}
	extra, _ := raw["extraStores"].(map[string]any)
	if extra == nil {
		extra = map[string]any{}
	}
	have := func(key, p string) bool {
		list, _ := extra[key].([]any)
		if s, ok := extra[key].(string); ok {
			list = []any{s}
		}
		for _, v := range list {
			if s, _ := v.(string); s == p {
				return true
			}
		}
		return false
	}
	put := func(key, p string) {
		var list []any
		switch v := extra[key].(type) {
		case []any:
			list = v
		case string:
			list = []any{v}
		}
		extra[key] = append(list, p)
	}

	for _, p := range c.DiscoverProfiles() {
		if p.Registered || have(p.Key, p.Path) {
			res.Already = append(res.Already, p)
			continue
		}
		put(p.Key, p.Path)
		res.Added = append(res.Added, p)
	}
	for key, paths := range opts.Add {
		if !knownStoreKey(key) {
			return res, fmt.Errorf("unknown store key %q (valid keys: %v)", key, StoreKeys())
		}
		for _, p := range paths {
			if have(key, p) {
				continue
			}
			put(key, p)
			res.Added = append(res.Added, Profile{Provider: strings.SplitN(key, ":", 2)[0], Key: key, Path: p})
		}
	}
	if len(res.Added) == 0 || opts.DryRun {
		return res, nil
	}
	raw["extraStores"] = extra
	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return res, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return res, err
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		return res, err
	}
	resetConfig()
	res.Wrote = true
	return res, nil
}

// DiscoverProfiles on the default client.
func DiscoverProfiles() []Profile { return defaultClient().DiscoverProfiles() }
