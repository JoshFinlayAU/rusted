package main

import "testing"

// A stamped version passes through untouched: release builds are authoritative.
func TestBuildVersionStamped(t *testing.T) {
       version = "1.2.3"
       t.Cleanup(func() { version = "" })
       if got := buildVersion(); got != "1.2.3" {
               t.Fatalf("buildVersion() = %q, want 1.2.3", got)
       }
}

// A Go pseudo-version (untagged source build, e.g. via `go install ...@main`)
// is reported as a dev build: the 0.0.0 base is a placeholder and must not be
// read as older than any real release (LibreNMS plugin minimum-version check).
func TestNormalizeVersion(t *testing.T) {
       cases := []struct{ in, want string }{
               {"v0.0.0-20261102052057-fc3960e69e46", "dev-fc3960e69e46"},
               {"0.0.0-20261102052057-fc3960e", "dev-fc3960e"},
               {"1.2.3+dirty", "1.2.3"},
               {"v1.2.3", "1.2.3"},
               {"0.2.0-rc.1", "0.2.0-rc.1"},
               {"", "dev"},
               {"(devel)", "dev"},
       }
       for _, c := range cases {
               if got := normalizeVersion(c.in); got != c.want {
                       t.Errorf("normalizeVersion(%q) = %q, want %q", c.in, got, c.want)
               }
       }
}
