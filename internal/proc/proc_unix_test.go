//go:build unix

package proc

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func sh(script string) Spec {
	return Spec{Path: "/bin/sh", Args: []string{"-c", script}}
}

func TestRunExitCode(t *testing.T) {
	for _, tc := range []struct {
		script string
		want   int
	}{
		{"exit 0", 0},
		{"exit 3", 3},
		{"kill -9 $$", -1},
	} {
		code, err := Run(context.Background(), sh(tc.script))
		if err != nil {
			t.Fatalf("%q: unexpected err %v", tc.script, err)
		}
		if code != tc.want {
			t.Errorf("%q: exit code = %d, want %d", tc.script, code, tc.want)
		}
	}
}

func TestRunStartError(t *testing.T) {
	_, err := Run(context.Background(), Spec{Path: "/nonexistent/cmd"})
	if err == nil {
		t.Fatal("expected start error")
	}
}

func TestRunStdinIsDevNull(t *testing.T) {
	var out bytes.Buffer
	s := sh(`cat; echo done`)
	s.Stdout = &out
	if _, err := Run(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if out.String() != "done\n" {
		t.Errorf("stdout = %q", out.String())
	}
}

// 超时后孙进程也要被清理
func TestRunTimeoutKillsProcessGroup(t *testing.T) {
	for _, detach := range []bool{false, true} {
		var out bytes.Buffer
		s := sh(`sleep 30 & echo $!; wait`)
		s.Stdout = &out
		s.Detach = detach
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		start := time.Now()
		_, err := Run(ctx, s)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("detach=%v: err = %v, want DeadlineExceeded", detach, err)
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("detach=%v: Run took %s", detach, d)
		}
		pid, convErr := strconv.Atoi(strings.TrimSpace(out.String()))
		if convErr != nil {
			t.Fatalf("detach=%v: bad pid output %q", detach, out.String())
		}
		assertGone(t, pid)
	}
}

// KillGrace > 0 时先发 SIGTERM，脚本可以在 trap 中收尾
func TestRunKillGraceSendsTERMFirst(t *testing.T) {
	var out bytes.Buffer
	s := sh(`trap 'echo cleanup; exit 0' TERM; sleep 30 & wait`)
	s.Stdout = &out
	s.Detach = true
	s.KillGrace = 2 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := Run(ctx, s); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(out.String(), "cleanup") {
		t.Errorf("trap not executed, stdout = %q", out.String())
	}
}

// Detach 后没有控制终端，读 /dev/tty 立即失败而不是挂起
func TestRunDetachHasNoControllingTTY(t *testing.T) {
	var out bytes.Buffer
	s := sh(`if (: </dev/tty) 2>/dev/null; then echo tty; else echo notty; fi`)
	s.Stdout = &out
	s.Detach = true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := Run(ctx, s); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "notty" {
		t.Errorf("stdout = %q, want notty", out.String())
	}
}

func assertGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("process %d still alive", pid)
}
