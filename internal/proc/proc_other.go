//go:build !unix

package proc

import (
	"os/exec"
	"time"
)

// setupProcess 在非 unix 平台上退化为默认行为：只终止直接子进程，依赖 WaitDelay 兜底
func setupProcess(cmd *exec.Cmd, detach bool, grace time.Duration) {}
