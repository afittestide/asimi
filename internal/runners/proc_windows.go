//go:build windows

package runners

import "os/exec"

// setProcessGroup leaves cmd on the default cancel, which kills only the direct
// child. Process-tree kill is not implemented on Windows.
func setProcessGroup(*exec.Cmd) {}

// processAlive cannot verify a process on Windows. Reporting alive keeps every
// container whose owner is unknown — fail safe, not loud — so reconciliation
// there is a no-op rather than a container killer.
func processAlive(int) bool {
	return true
}
