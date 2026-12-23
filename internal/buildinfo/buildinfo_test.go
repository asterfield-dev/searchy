package buildinfo

import "testing"

// A plain `go build` (no -ldflags) must still identify itself: these defaults
// are what /healthz and logs report when nothing was stamped at link time.
func TestDefaultsIdentifyAPlainBuild(t *testing.T) {
	if Version == "" {
		t.Error("Version default is empty")
	}
	if Commit == "" {
		t.Error("Commit default is empty")
	}
	if Date == "" {
		t.Error("Date default is empty")
	}
}
