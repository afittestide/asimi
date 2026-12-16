package runners

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"

	"github.com/afittestide/asimi/internal/repo"
)

// Sandbox container labels. They let a later process reconcile on-disk podman
// state against live processes: a container whose asimi.owner_pid is not a
// live process is an orphan from a dead session and can be reaped.
const (
	// SandboxLabelProject scopes a container to a project slug.
	SandboxLabelProject = "asimi.project"
	// SandboxLabelOwnerPID records the PID that created the container.
	SandboxLabelOwnerPID = "asimi.owner_pid"
	// SandboxLabelEdict records the edict a per-edict container serves. It is
	// absent on the connection runner, which serves no single edict.
	SandboxLabelEdict = "asimi.edict"
	// SandboxLabelAuthority is a fingerprint of the granted authority the
	// container was created under: the additional mounts (source, destination,
	// read-only) and the passthrough env names. Mounts and env are baked into
	// the container spec at create time, so a container created under a
	// different grant cannot be adopted — reusing it would enforce someone
	// else's grant. The owner pid alone does not catch this: the same client
	// process binds a restrictive mandate first and the Ruler's granted one
	// after the trust dialog (edicts 1036, 1166).
	SandboxLabelAuthority = "asimi.authority"
)

// SandboxLabels returns the labels stamped on every sandbox container this
// process creates. edictID 0 (the connection runner) omits the edict label.
// authority is the fingerprint from SandboxAuthority; an empty value omits the
// label (a runner with no mandate bound, e.g. a test or a host-fallback path).
func SandboxLabels(slug string, ownerPID int, edictID uint, authority string) map[string]string {
	labels := map[string]string{
		SandboxLabelProject:  repo.SanitizeSegment(slug),
		SandboxLabelOwnerPID: strconv.Itoa(ownerPID),
	}
	if edictID > 0 {
		labels[SandboxLabelEdict] = strconv.FormatUint(uint64(edictID), 10)
	}
	if authority != "" {
		labels[SandboxLabelAuthority] = authority
	}
	return labels
}

// SandboxAuthority fingerprints the authority a container bakes into its spec:
// the granted additional mounts (source, destination, read-only) and the
// passthrough env names. It is the grant's effect on the container, not the
// whole config: mounts and env are what createContainer turns into the podman
// spec, so two grants that differ here cannot share a container.
//
// The fingerprint is order-independent (mounts and env are sorted) so a
// reordered config does not force a cold container, and it is stable across
// processes so an adopted container is compared like for like.
func SandboxAuthority(sb *Config) string {
	if sb == nil {
		return ""
	}
	parts := make([]string, 0, len(sb.AdditionalMounts)+len(sb.PassthroughEnv))
	for _, m := range sb.AdditionalMounts {
		parts = append(parts, "m:"+m.Source+"\x00"+m.Destination+"\x00"+strconv.FormatBool(m.ReadOnly))
	}
	for _, name := range sb.PassthroughEnv {
		parts = append(parts, "e:"+name)
	}
	sort.Strings(parts)
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:8])
}

// sandboxContainerPrefix is the name prefix shared by every container this
// project's sandboxes ever had, labeled or not. The startup janitor matches it
// so containers created before labels existed are still visible.
func sandboxContainerPrefix(slug string) string {
	return "asimi-shell-" + repo.SanitizeSegment(slug) + "-"
}
