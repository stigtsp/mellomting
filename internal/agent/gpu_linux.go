package agent

import (
	"os/exec"
	"syscall"
)

// setChildDeath has the kernel kill nvidia-smi if the agent dies
// without stopping it, so a crash leaves no orphan sampling the GPUs.
func setChildDeath(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
