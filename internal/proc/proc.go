// Package proc 负责启动并管理子进程：进程组/会话隔离、超时与取消时终止整个进程组。
// CLI 的补全执行与 MCP 的工具执行共用这一层，上层语义（参数如何传入、输出如何处理）各自实现。
package proc

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"time"
)

// pipeWaitDelay 是进程结束（或被终止）后等待输出管道关闭的额外时间，
// 防止后台孙进程持有管道导致 Wait 永久阻塞。
const pipeWaitDelay = 500 * time.Millisecond

// Spec 描述一次进程执行
type Spec struct {
	Path   string
	Args   []string
	Env    []string // nil 表示继承当前进程环境
	Dir    string
	Stdin  io.Reader // nil 表示 /dev/null
	Stdout io.Writer // nil 表示丢弃
	Stderr io.Writer // nil 表示丢弃
	// Detach 为 true 时以新会话（setsid）启动，脱离控制终端，读 /dev/tty 会直接失败；
	// 为 false 时只放入独立进程组（setpgid）。两种情况下 ctx 结束时都会终止整个进程组。
	Detach bool
	// KillGrace 为 0 时 ctx 结束立即对进程组发 SIGKILL；
	// 大于 0 时先发 SIGTERM，等待 KillGrace 后再发 SIGKILL，给脚本留出清理时间。
	KillGrace time.Duration
}

// Run 启动进程并等待其退出。
// 进程正常结束（无论退出码）时返回 (退出码, nil)，被信号终止时退出码为 -1；
// ctx 结束导致进程被终止时返回 ctx.Err()；无法启动时返回启动错误。
func Run(ctx context.Context, s Spec) (int, error) {
	cmd := exec.CommandContext(ctx, s.Path, s.Args...)
	cmd.Env = s.Env
	cmd.Dir = s.Dir
	cmd.Stdin = s.Stdin
	cmd.Stdout = s.Stdout
	cmd.Stderr = s.Stderr
	setupProcess(cmd, s.Detach, s.KillGrace)
	cmd.WaitDelay = s.KillGrace + pipeWaitDelay

	err := cmd.Run()
	if ctxErr := ctx.Err(); ctxErr != nil && cmd.Process != nil {
		return -1, ctxErr
	}
	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), nil
	}
	// 进程已退出，只是有孙进程持有输出管道超过 WaitDelay
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil {
		return cmd.ProcessState.ExitCode(), nil
	}
	return -1, err
}
