package court

import (
	"regexp"
	"testing"

	"github.com/blang/semver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// goImageVersionSites are the container image pins that carry a Go toolchain.
// Each is a (file, regexp) pair whose submatch 1 is the Go version.
var goImageVersionSites = []struct {
	file    string
	pattern string
}{
	{"Dockerfile", `(?m)^FROM\s+--platform=\$BUILDPLATFORM\s+golang:(\d+\.\d+\.\d+)-`},
	{".github/workflows/ci.yml", `golang:(\d+\.\d+\.\d+)-`},
	{"internal/runners/podman_test.go", `integrationImage\s*=\s*"docker\.io/library/golang:(\d+\.\d+\.\d+)-`},
}

// TestGoPinsMeetSecurityFloor wires goFixFloor, which guarded nothing: it was
// declared for GO-2026-6809 and read by no test, so a pin could drop below the
// release fixing that advisory and only `just get-vuln` would notice. Every Go
// version site — the go.mod directive, both ci.yml go-version pins, and every
// golang:<ver> image reference — must be at or above the floor.
//
// This is the same defect class e1156 fixed for ciGoVersions: a helper written
// to guard the version pins, left dead while the pins moved.
func TestGoPinsMeetSecurityFloor(t *testing.T) {
	directive := goModToolchain(t, readRootFile(t, "go.mod"))
	assert.False(t, directive.LT(goFixFloor),
		"go.mod declares Go %s, below the GO-2026-6809 fix floor %s", directive, goFixFloor)

	for _, pin := range ciGoVersions(t, readRootFile(t, ".github/workflows/ci.yml")) {
		assert.False(t, pin.LT(goFixFloor),
			".github/workflows/ci.yml pins Go %s, below the GO-2026-6809 fix floor %s", pin, goFixFloor)
	}

	for _, site := range goImageVersionSites {
		matches := regexp.MustCompile(site.pattern).FindAllStringSubmatch(readRootFile(t, site.file), -1)
		require.NotEmpty(t, matches, "%s must pin a golang:<x.y.z> image", site.file)
		for _, m := range matches {
			v, err := semver.ParseTolerant(m[1])
			require.NoError(t, err, "parse Go version %q in %s", m[1], site.file)
			assert.False(t, v.LT(goFixFloor),
				"%s pins Go %s, below the GO-2026-6809 fix floor %s", site.file, v, goFixFloor)
		}
	}
}
