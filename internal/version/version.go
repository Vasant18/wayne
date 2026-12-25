// Package version names the build. The release build sets the three values
// with -ldflags; a plain `go build` reports a development build.
package version

import "fmt"

var (
	Version = "v0.1.0-dev"
	Commit  = "unknown"
	Date    = "unknown"
)

// String is the line a command prints for -version.
func String(command string) string {
	return fmt.Sprintf("%s %s (commit %s, built %s)", command, Version, Commit, Date)
}
