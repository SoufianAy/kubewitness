// Package version holds build information injected at link time.
package version

// These are set via -ldflags "-X" by the release build.
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)

// String returns a human-readable version string.
func String() string {
	return Version + " (commit " + Commit + ", built " + Date + ")"
}
