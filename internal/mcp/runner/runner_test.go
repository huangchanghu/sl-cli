package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sl-cli/internal/mcp/spec"
)

// 打印每个 argv 元素与相关环境变量，便于断言参数原样到达
const echoTools = `
version: 1
env_files: [.env]
vars: {prefix: PFX}
toolsets:
  - name: t
    defaults:
      env: {FROM_TOOL: tool}
    tools:
      - name: echo_shell
        description: print argv and env for testing purposes
        annotations: {}
        params:
          - {name: text, type: string, free_text: true, description: x}
          - {name: n, type: integer, required: false, description: x}
          - {name: flag, type: boolean, required: false, default: false, description: x}
          - {name: mode, type: string, enum: [a, b], required: false, description: x}
        run:
          type: shell
          script: |
            for a in "$@"; do printf '<%s>\n' "$a"; done
            printf 'ENV text=%s n=%s mcp=%s tool=%s file=%s from_tool=%s\n' "$SL_ARG_TEXT" "$SL_ARG_N" "$SL_CLI_MCP" "$SL_TOOL_NAME" "$FROM_FILE" "$FROM_TOOL"
          args:
            - "{{.vars.prefix}}"
            - "{{.params.text}}"
            - "{{if .params.n}}--n={{.params.n}}{{end}}"
            - "{{if .params.flag}}--flag{{end}}"
            - "{{.params.mode}}"
      - name: echo_exec
        description: exec printf directly without any shell
        annotations: {}
        params:
          - {name: text, type: string, free_text: true, description: x}
        run:
          type: exec
          command: printf
          args: ["<%s>", "{{.params.text}}"]
      - name: sleeper
        description: sleep longer than the timeout for testing
        annotations: {}
        timeout: 300ms
        run:
          type: shell
          script: 'echo started; sleep 30 & wait'
      - name: failer
        description: write to stderr and exit with code 3
        annotations: {}
        run:
          type: shell
          script: 'echo out; echo bad >&2; exit 3'
      - name: tty_reader
        description: try to read from the controlling terminal
        annotations: {}
        timeout: 5s
        run:
          type: shell
          script: 'read -r x </dev/tty && echo got'
      - name: big
        description: print colored and multi-byte output beyond the limit
        annotations: {}
        output: {max_bytes: 10}
        run:
          type: shell
          script: 'printf "\033[31m中文中文中文\033[0m"'
      - name: json_obj
        description: print a json object for testing structured output
        annotations: {}
        output: {format: json}
        run: {type: shell, script: 'echo "{\"a\":1}"'}
      - name: json_arr
        description: print a json array for testing structured output
        annotations: {}
        output: {format: json}
        run: {type: shell, script: 'echo "[1,2]"'}
      - name: json_bad
        description: print invalid json for testing structured output
        annotations: {}
        output: {format: json}
        run: {type: shell, script: 'echo not-json'}
`

func setup(t *testing.T) (*Runner, map[string]*spec.ToolDef, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("FROM_FILE=v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "mcp_tools.yaml")
	if err := os.WriteFile(p, []byte(echoTools), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := spec.Load(p, spec.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.HasErrors() {
		t.Fatalf("issues: %v", res.Issues)
	}
	tools := map[string]*spec.ToolDef{}
	for _, td := range res.Tools {
		tools[td.Name] = td
	}
	return New(res), tools, dir
}

func call(t *testing.T, r *Runner, td *spec.ToolDef, args string) (*Outcome, Result) {
	t.Helper()
	o := r.Call(context.Background(), td, json.RawMessage(args))
	return o, o.Result(td)
}

func TestInjectionArgsArriveVerbatim(t *testing.T) {
	r, tools, dir := setup(t)
	marker := filepath.Join(dir, "pwned")
	payloads := []string{
		"$(touch " + marker + ")",
		"`touch " + marker + "`",
		"'; touch " + marker + "; '",
		"\"; touch " + marker + "; \"",
		"-o",
		"line1\nline2",
		"{{.vars.prefix}}",
	}
	for _, name := range []string{"echo_shell", "echo_exec"} {
		for _, p := range payloads {
			args, _ := json.Marshal(map[string]any{"text": p})
			o, res := call(t, r, tools[name], string(args))
			if o.Status != StatusOK {
				t.Fatalf("%s %q: status %s %v", name, p, o.Status, res.Texts)
			}
			if !strings.Contains(string(o.Stdout), "<"+p+">") {
				t.Errorf("%s: payload %q not passed verbatim, stdout=%q", name, p, o.Stdout)
			}
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("payload was executed")
	}
}

func TestArgsRenderingAndEnv(t *testing.T) {
	r, tools, _ := setup(t)
	o, _ := call(t, r, tools["echo_shell"], `{"text":"hi","n":5,"flag":true,"mode":"b"}`)
	want := "<PFX>\n<hi>\n<--n=5>\n<--flag>\n<b>\nENV text=hi n=5 mcp=1 tool=echo_shell file=v1 from_tool=tool\n"
	if string(o.Stdout) != want {
		t.Errorf("stdout = %q\nwant     %q", o.Stdout, want)
	}

	// 可选参数未传、布尔默认 false 时对应元素被丢弃
	o, _ = call(t, r, tools["echo_shell"], `{"text":"hi"}`)
	if !strings.HasPrefix(string(o.Stdout), "<PFX>\n<hi>\nENV text=hi n= ") {
		t.Errorf("stdout = %q", o.Stdout)
	}
}

// env_files 每次调用重新读取
func TestEnvFilesReloaded(t *testing.T) {
	r, tools, dir := setup(t)
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("FROM_FILE=v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o, _ := call(t, r, tools["echo_shell"], `{"text":"x"}`)
	if !strings.Contains(string(o.Stdout), "file=v2") {
		t.Errorf("stdout = %q", o.Stdout)
	}
}

func TestInvalidArgs(t *testing.T) {
	r, tools, _ := setup(t)
	for _, args := range []string{`{}`, `{"text":"x","mode":"zzz"}`, `{"text":"x","n":1.5}`, `{"text":"x","extra":1}`, `[1]`} {
		o, res := call(t, r, tools["echo_shell"], args)
		if o.Status != StatusInvalid || !res.IsError {
			t.Errorf("%s: status = %s", args, o.Status)
		}
		if o.Stdout != nil {
			t.Errorf("%s: process must not run", args)
		}
	}
	_, res := call(t, r, tools["echo_shell"], `{"text":"x","mode":"zzz"}`)
	if !strings.Contains(res.Texts[0], "param mode") {
		t.Errorf("message = %q", res.Texts[0])
	}
}

func TestTimeout(t *testing.T) {
	r, tools, _ := setup(t)
	start := time.Now()
	o, res := call(t, r, tools["sleeper"], `{}`)
	if o.Status != StatusTimeout || !res.IsError {
		t.Fatalf("status = %s", o.Status)
	}
	if d := time.Since(start); d > KillGrace+2*time.Second {
		t.Errorf("took %s", d)
	}
	if !strings.Contains(strings.Join(res.Texts, "\n"), "started") {
		t.Errorf("partial output missing: %v", res.Texts)
	}
}

func TestCanceled(t *testing.T) {
	r, tools, _ := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	o := r.Call(ctx, tools["sleeper"], nil)
	if o.Status != StatusCanceled {
		t.Errorf("status = %s", o.Status)
	}
}

func TestFailed(t *testing.T) {
	r, tools, _ := setup(t)
	o, res := call(t, r, tools["failer"], `{}`)
	if o.Status != StatusFailed || o.ExitCode != 3 || !res.IsError {
		t.Fatalf("status = %s code = %d", o.Status, o.ExitCode)
	}
	want := []string{"exit code 3", "[stderr]\nbad", "[stdout]\nout"}
	if strings.Join(res.Texts, "|") != strings.Join(want, "|") {
		t.Errorf("texts = %q", res.Texts)
	}
}

func TestNoTTY(t *testing.T) {
	r, tools, _ := setup(t)
	start := time.Now()
	o, _ := call(t, r, tools["tty_reader"], `{}`)
	if o.Status != StatusFailed {
		t.Errorf("status = %s", o.Status)
	}
	if time.Since(start) > 2*time.Second {
		t.Error("reading /dev/tty should fail immediately")
	}
}

func TestTruncateAndStripANSI(t *testing.T) {
	r, tools, _ := setup(t)
	_, res := call(t, r, tools["big"], `{}`)
	// 10 字节 = ESC[31m(5) + "中"(3) + 半个字符(2)，半个字符应被去掉
	want := "中\n[truncated: 27 bytes total]"
	if res.Texts[0] != want {
		t.Errorf("text = %q, want %q", res.Texts[0], want)
	}
}

func TestJSONOutput(t *testing.T) {
	r, tools, _ := setup(t)
	_, res := call(t, r, tools["json_obj"], `{}`)
	if m, ok := res.Structured.(map[string]any); !ok || m["a"] != float64(1) || res.IsError {
		t.Errorf("structured = %#v", res.Structured)
	}
	_, res = call(t, r, tools["json_arr"], `{}`)
	if m, ok := res.Structured.(map[string]any); !ok || len(m["result"].([]any)) != 2 {
		t.Errorf("structured = %#v", res.Structured)
	}
	_, res = call(t, r, tools["json_bad"], `{}`)
	if !res.IsError || !strings.HasPrefix(res.Texts[0], "invalid JSON output") {
		t.Errorf("res = %#v", res)
	}
}
