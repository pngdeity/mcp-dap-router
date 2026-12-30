// Package version exposes build-time release metadata populated via -ldflags.
package version

import (
	"fmt"
	"runtime/debug"
	"strings"
)

// Version, Commit, and Date are overridden at release build time via -ldflags.
var (
	Version = "dev"
	Commit  = ""
	Date    = ""
)

// Details holds structured build metadata for CLI JSON output and MCP responses.
type Details struct {
	Version string `json:"version"`
	Commit  string `json:"commit,omitempty"`
	Date    string `json:"date,omitempty"`
}

// Short returns the bare version string without a leading "v".
func Short() string {
	if Version != "" && Version != "dev" {
		return strings.TrimPrefix(Version, "v")
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return strings.TrimPrefix(bi.Main.Version, "v")
	}
	return "dev"
}

// Get returns the structured version details.
func Get() Details {
	return Details{
		Version: Short(),
		Commit:  Commit,
		Date:    Date,
	}
}

// Info formats a human-readable version string with optional commit and build date.
func Info() string {
	v := Short()
	switch {
	case Commit != "" && Date != "":
		return fmt.Sprintf("%s (%s, %s)", v, Commit, Date)
	case Commit != "":
		return fmt.Sprintf("%s (%s)", v, Commit)
	case Date != "":
		return fmt.Sprintf("%s (%s)", v, Date)
	default:
		return v
	}
}
