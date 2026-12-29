package crossmem

import "context"

// Package-level functions run on the default client (see defaultClient): config
// from $CROSSMEM_CONFIG or the default path, current sessions and debug output
// from the environment. Code embedding crossmem should prefer New.

// Every function here that reads many sessions waits for the gate (gate.go)
// first, so that only one of them runs at a time.

// SearchSessions is Client.Search on the default client.
func SearchSessions(opts SearchOptions) ([]Hit, error) {
	return defaultClient().Search(context.Background(), opts)
}

// SearchSessionsMany is Client.SearchMany on the default client.
func SearchSessionsMany(opts SearchOptions, queries []string) ([]QueryHits, error) {
	return defaultClient().SearchMany(context.Background(), opts, queries)
}

// ListSessions lists sessions across every store on the default client.
func ListSessions(opts ListOptions) ([]Session, error) {
	c := defaultClient()
	return gated(c, func() ([]Session, error) { return c.listSessions(opts) })
}

// BuildContext renders a bundle of the most recent sessions matching the folder.
func BuildContext(opts ListOptions) (string, error) {
	c := defaultClient()
	return gated(c, func() (string, error) { return c.buildContext(opts) })
}

// BuildSessionContext renders a bundle for one session identified by its Ref.
func BuildSessionContext(ref string, cwd string, full bool) (string, error) {
	c := defaultClient()
	return gated(c, func() (string, error) { return c.buildSessionContext(ref, cwd, full) })
}

// UpdateContext writes <folder>/.crossmem/ for the sessions matching opts.
func UpdateContext(opts ListOptions) (UpdateResult, error) {
	c := defaultClient()
	return gated(c, func() (UpdateResult, error) { return c.updateContext(opts) })
}

// DiscoverStores reports every known store location and whether it exists.
func DiscoverStores() ([]Store, error) { return defaultClient().discoverStores() }

// EffectiveStores reports the candidate paths for every store.
func EffectiveStores() []StoreCandidate { return defaultClient().effectiveStores() }

// UserDefaults returns the defaults block of the user config.
func UserDefaults() Defaults { return defaultClient().userDefaults() }

// ExportConversations writes sessions' Q&A to one qa.jsonl, or to train.jsonl
// with ExportFormatChat, after applying the filters in opts.
func ExportConversations(opts ConvExportOptions) (ConvExportResult, error) {
	c := defaultClient()
	return gated(c, func() (ConvExportResult, error) { return c.exportConversations(opts) })
}

// ImportConversations merges a qa.jsonl into a folder's .crossmem/.
func ImportConversations(opts ConvImportOptions) (ConvImportResult, error) {
	c := defaultClient()
	return gated(c, func() (ConvImportResult, error) { return c.importConversations(opts) })
}

// DefaultDumpDir is the dump directory from the config, else ~/.assets/convdump.
func DefaultDumpDir() string { return defaultClient().defaultDumpDir() }

// ExportDump mirrors every store into one dump directory.
func ExportDump(opts ExportOptions) (DumpManifest, error) {
	c := defaultClient()
	return gated(c, func() (DumpManifest, error) { return c.exportDump(opts) })
}

// ImportDump restores a dump directory into this machine's stores.
func ImportDump(opts ImportOptions) (ImportResult, error) {
	c := defaultClient()
	return gated(c, func() (ImportResult, error) { return c.importDump(opts) })
}

// SyncDump pushes or pulls the dump directory with rclone.
func SyncDump(opts SyncOptions) (SyncResult, error) {
	// Not gated: rclone does the work, and may take minutes over the network.
	return defaultClient().syncDump(opts)
}
