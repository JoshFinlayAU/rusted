package main

import (
	"regexp"
	"runtime/debug"
	"strings"
)

// version is stamped by release builds: -ldflags "-X main.version=1.2.3".
var version = ""

// pseudoVersion matches a Go pseudo-version such as
// "0.0.0-20261102052057-fc3960e69e46" (or v-prefixed), which the toolchain
// records for a source build of an untagged module (e.g. `go install
// ...@main`). The 0.0.0 base is a placeholder, not a release: reporting it
// verbatim makes version checks (the LibreNMS plugin's minimum-version check)
// read it as older than any real release. It is reworded to a dev build.
var pseudoVersion = regexp.MustCompile(`^v?0\.0\.0-\d{14}-([0-9a-f]{7,12})(\+.*)?$`)

// buildVersion is the stamped version, else what the Go toolchain recorded
// (a module version for `go install`, a commit for a source build), else "dev".
func buildVersion() string {
	if version != "" {
		return version
	}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	if v := bi.Main.Version; v != "" && v != "(devel)" {
		return normalizeVersion(v)
	}
	for _, s := range bi.Settings {
		if s.Key == "vcs.revision" && len(s.Value) >= 12 {
			return "dev-" + s.Value[:12]
		}
	}
	return "dev"
}

// normalizeVersion rewords the toolchain's module version into what rusted
// reports: a release ("v1.2.3", with the v dropped) or a dev build.
func normalizeVersion(v string) string {
	if v == "" || v == "(devel)" {
		return "dev"
	}
	if m := pseudoVersion.FindStringSubmatch(v); m != nil {
		return "dev-" + m[1]
	}
	// Drop build metadata ("1.2.3+dirty" reports as "1.2.3"); keep prereleases.
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	return strings.TrimPrefix(v, "v")
}

