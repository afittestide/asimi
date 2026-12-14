package court

import (
	"regexp"
	"testing"

	"github.com/blang/semver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCIGoVersionPinsMatchGoMod closes the recurrence class that let e1156's
// toolchain move go half-done: nothing guarded the CI `go-version` pins, so a
// go.mod bump that forgot them failed only at release time (or worse, on a
// later cold CI run). ciGoVersions existed for exactly this check and was dead
// code; this test calls it.
func TestCIGoVersionPinsMatchGoMod(t *testing.T) {
	want := goModToolchain(t, readRootFile(t, "go.mod"))

	const workflow = ".github/workflows/ci.yml"
	pins := ciGoVersions(t, readRootFile(t, workflow))
	require.NotEmpty(t, pins, "%s must pin the Go version", workflow)
	for _, pin := range pins {
		assert.True(t, pin.EQ(want),
			"%s pins Go %s but go.mod declares %s — a split toolchain builds CI against a version the module does not target",
			workflow, pin, want)
	}
}

// TestCIDockerImagesMatchGoMod guards the same class for the golang image pins
// in ci.yml — specifically the podman smoke image, which was unguarded.
// TestRootDockerfileCloudRunContract already covers the root Dockerfile.
func TestCIDockerImagesMatchGoMod(t *testing.T) {
	want := goModToolchain(t, readRootFile(t, "go.mod"))
	ci := readRootFile(t, ".github/workflows/ci.yml")

	matches := regexp.MustCompile(`golang:(\d+\.\d+\.\d+)-`).FindAllStringSubmatch(ci, -1)
	require.NotEmpty(t, matches, "ci.yml must reference a golang:<version> image for the podman smoke test")
	for _, m := range matches {
		img, err := semver.ParseTolerant(m[1])
		require.NoError(t, err, "parse golang image version %q", m[1])
		assert.True(t, img.EQ(want),
			"ci.yml runs golang:%s but go.mod declares %s — the smoke image must be the toolchain CI builds with",
			img, want)
	}
}
