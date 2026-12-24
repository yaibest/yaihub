// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"os/exec"
	"syscall"
)

// setGroup 让子进程自成一组，终止时连同它的子进程一起终止。
func setGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

func killGroup(cmd *exec.Cmd) { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
