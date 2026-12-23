// Package runner 执行一次 MCP 工具调用：参数校验 → argv 渲染 → 环境构建 → 进程执行 → 结果组装。
// 参数只会以独立 argv 元素或 SL_ARG_* 环境变量的形式传给进程，永远不会拼进脚本文本。
package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"sl-cli/internal/dotenv"
	"sl-cli/internal/mcp/spec"
	"sl-cli/internal/proc"
)

// KillGrace 是超时或取消后 SIGTERM 到 SIGKILL 的间隔，给脚本留出清理共享状态的时间
const KillGrace = 2 * time.Second

// stderrMaxBytes 是 stderr 的保留上限
const stderrMaxBytes = 16 * 1024

type Status string

const (
	StatusOK         Status = "ok"
	StatusFailed     Status = "failed"
	StatusInvalid    Status = "invalid"
	StatusTimeout    Status = "timeout"
	StatusCanceled   Status = "canceled"
	StatusStartError Status = "start_error"
	StatusBusy       Status = "busy"
)

// Outcome 是一次调用的原始执行结果
type Outcome struct {
	Status      Status
	ExitCode    int
	Stdout      []byte
	Stderr      []byte
	StdoutTotal int64 // 截断前的字节数
	StderrTotal int64
	Duration    time.Duration
	Detail      string
	Args        map[string]any // 校验并补齐默认值后的参数，供审计使用
}

type Runner struct {
	baseEnv  []string
	envFiles []string
	vars     map[string]string
}

// New 记录 serve 启动时的进程环境快照，env_files 在每次调用时重新读取
func New(res *spec.Resolved) *Runner {
	return &Runner{baseEnv: os.Environ(), envFiles: res.EnvFiles, vars: res.Vars}
}

// Call 执行工具；ctx 被取消（客户端取消、服务关闭）时终止进程
func (r *Runner) Call(ctx context.Context, t *spec.ToolDef, raw json.RawMessage) *Outcome {
	start := time.Now()
	o := r.call(ctx, t, raw)
	o.Duration = time.Since(start)
	return o
}

func (r *Runner) call(ctx context.Context, t *spec.ToolDef, raw json.RawMessage) *Outcome {
	args, err := decodeArgs(t, raw)
	if err != nil {
		return &Outcome{Status: StatusInvalid, Detail: err.Error(), ExitCode: -1}
	}
	o := &Outcome{Args: args, ExitCode: -1}

	argv, err := renderArgs(t, args, r.vars)
	if err != nil {
		o.Status, o.Detail = StatusInvalid, err.Error()
		return o
	}
	env, err := r.buildEnv(t, args)
	if err != nil {
		o.Status, o.Detail = StatusStartError, err.Error()
		return o
	}

	// shell: <interpreter> -c <script> <tool-name> <args...>，参数即脚本的 $1..$n
	procArgs := argv
	if t.RunType == "shell" {
		procArgs = append([]string{"-c", t.Script, t.Name}, argv...)
	}

	runCtx, cancel := context.WithTimeout(ctx, t.Timeout)
	defer cancel()
	stdout := &capBuffer{max: t.Output.MaxBytes}
	stderr := &capBuffer{max: stderrMaxBytes}
	code, err := proc.Run(runCtx, proc.Spec{
		Path:      t.Path,
		Args:      procArgs,
		Env:       env,
		Dir:       t.Cwd,
		Stdout:    stdout,
		Stderr:    stderr,
		Detach:    true,
		KillGrace: KillGrace,
	})
	o.ExitCode = code
	o.Stdout, o.StdoutTotal = stdout.buf, stdout.total
	o.Stderr, o.StderrTotal = stderr.buf, stderr.total

	switch {
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
		o.Status, o.Detail = StatusTimeout, fmt.Sprintf("timeout after %s", t.Timeout)
	case err != nil && ctx.Err() != nil:
		o.Status, o.Detail = StatusCanceled, "canceled"
	case err != nil:
		o.Status, o.Detail = StatusStartError, fmt.Sprintf("failed to start: %v", err)
	case code != 0:
		o.Status = StatusFailed
		if code < 0 {
			o.Detail = "terminated by signal"
		} else {
			o.Detail = fmt.Sprintf("exit code %d", code)
		}
	default:
		o.Status = StatusOK
	}
	return o
}

// decodeArgs 解码参数、补齐默认值并按 inputSchema 校验
func decodeArgs(t *spec.ToolDef, raw json.RawMessage) (map[string]any, error) {
	args := map[string]any{}
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if err := json.Unmarshal(trimmed, &args); err != nil {
			return nil, fmt.Errorf("arguments must be a JSON object: %v", err)
		}
	}
	if err := t.Validator.ApplyDefaults(&args); err != nil {
		return nil, fmt.Errorf("apply defaults: %v", err)
	}
	if err := t.Validator.Validate(args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %s", tidyValidationError(err))
	}
	return args, nil
}

// tidyValidationError 去掉 jsonschema 报错中对 Agent 无意义的前缀
func tidyValidationError(err error) string {
	msg := strings.TrimPrefix(err.Error(), "validating root: ")
	if rest, ok := strings.CutPrefix(msg, "validating /properties/"); ok {
		if name, detail, found := strings.Cut(rest, ": "); found {
			return fmt.Sprintf("param %s: %s", name, detail)
		}
	}
	return msg
}

// templateParams 为所有声明过的参数准备模板值：未传的可选参数为空串，避免 map 缺失 key 时输出 <no value>
func templateParams(t *spec.ToolDef, args map[string]any) map[string]any {
	params := make(map[string]any, len(t.Params))
	for _, p := range t.Params {
		v, ok := args[p.Name]
		if !ok {
			params[p.Name] = ""
			continue
		}
		if f, isNum := v.(float64); isNum && p.Type == "integer" {
			params[p.Name] = int64(f)
			continue
		}
		params[p.Name] = v
	}
	return params
}

// renderArgs 逐个渲染 argv 元素，渲染结果为空串的元素丢弃
func renderArgs(t *spec.ToolDef, args map[string]any, vars map[string]string) ([]string, error) {
	data := map[string]any{"params": templateParams(t, args), "vars": vars}
	argv := make([]string, 0, len(t.ArgTmpls))
	for _, tmpl := range t.ArgTmpls {
		var buf bytes.Buffer
		if err := tmpl.Execute(&buf, data); err != nil {
			return nil, fmt.Errorf("render %s: %v", tmpl.Name(), err)
		}
		if buf.Len() > 0 {
			argv = append(argv, buf.String())
		}
	}
	return argv, nil
}

// buildEnv 按优先级从低到高叠加：serve 进程环境 < env_files（每次重读）< 工具 env < 固定变量 < SL_ARG_*
func (r *Runner) buildEnv(t *spec.ToolDef, args map[string]any) ([]string, error) {
	env := make(map[string]string, len(r.baseEnv)+16)
	for _, kv := range r.baseEnv {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	fileEnv, err := dotenv.Read(r.envFiles...)
	if err != nil {
		return nil, err
	}
	for k, v := range fileEnv {
		env[k] = v
	}
	for k, v := range t.Env {
		env[k] = v
	}
	env["SL_CLI_MCP"] = "1"
	env["SL_TOOL_NAME"] = t.Name
	env["SL_TOOLS_DIR"] = t.Dir
	for _, p := range t.Params {
		if v, ok := args[p.Name]; ok {
			env["SL_ARG_"+strings.ToUpper(p.Name)] = FormatValue(v, p.Type)
		}
	}

	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out, nil
}

// FormatValue 把参数值格式化为字符串（用于环境变量与审计）
func FormatValue(v any, typ string) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case float64:
		if typ == "integer" {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return fmt.Sprint(x)
	}
}

// capBuffer 最多保留 max 字节，超出部分丢弃但仍计数；Write 总是成功，避免子进程因管道写满而阻塞
type capBuffer struct {
	max   int
	buf   []byte
	total int64
}

func (c *capBuffer) Write(p []byte) (int, error) {
	n := len(p)
	c.total += int64(n)
	if room := c.max - len(c.buf); room > 0 {
		c.buf = append(c.buf, p[:min(n, room)]...)
	}
	return n, nil
}
