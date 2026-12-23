// Package buildinfo holds build-time version metadata, stamped at link time via
// -ldflags "-X searchy/internal/buildinfo.Version=...". The defaults mark a
// build that no release made; a version number here would go stale.
package buildinfo

var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)
