//go:build windows

package runners

import "os"

// processAlive cannot verify a process on Windows. Reporting alive keeps every
// container whose owner is unknown — fail safe, not loud — so reconciliation
// there is a no-op rather than a container killer.
func processAlive(int) bool {
	return true
}

// terminate ends p. Windows has no SIGTERM, so cancellation goes straight to
// Kill: the graceful grace in HostRunner.Run then simply buys nothing there.
func terminate(p *os.Process) error {
	return p.Kill()
}

// signalPID and killPID are no-ops on Windows: descendantPIDs yields none, and
// a recycled PID cannot be verified safe to signal.
func signalPID(int) {}

func killPID(int) {}

// descendantPIDs returns no descendants on Windows: there is no /proc to walk
// and no safe way to avoid signalling a recycled PID. Cancellation relies on
// the direct child's kill plus WaitDelay closing the capture pipes.
func descendantPIDs(int) []int {
	return nil
}
