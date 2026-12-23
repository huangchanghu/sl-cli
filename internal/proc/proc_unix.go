//go:build unix

package proc

import (
	"os/exec"
	"syscall"
	"time"
)

// setupProcess 让命令运行在独立进程组（或新会话）中，ctx 结束时终止整个进程组
func setupProcess(cmd *exec.Cmd, detach bool, grace time.Duration) {
	// setsid 同时会创建新进程组（pgid = pid），所以两种模式下都可以用 -pid 指代整个进程组
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: !detach, Setsid: detach}
	cmd.Cancel = func() error {
		pgid := -cmd.Process.Pid
		if grace <= 0 {
			return syscall.Kill(pgid, syscall.SIGKILL)
		}
		_ = syscall.Kill(pgid, syscall.SIGTERM)
		time.AfterFunc(grace, func() { _ = syscall.Kill(pgid, syscall.SIGKILL) })
		return nil
	}
}
