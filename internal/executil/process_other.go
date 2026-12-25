//go:build windows

package executil

import "os/exec"

// NOTE: Windows uses os/exec's direct child cancellation.
func CancelProcessGroup(cmd *exec.Cmd) {}
