//go:build !linux

package connector

import "os/exec"

// setChildDeath has no equivalent here; the child exits on its next
// write to the closed pipe.
func setChildDeath(*exec.Cmd) {}
