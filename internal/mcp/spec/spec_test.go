package spec

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const validTools = `
version: 1
server:
  instructions: test server
vars:
  greeting: hello
defaults:
  timeout: 30s
  env:
    A: top
toolsets:
  - name: demo
    defaults:
      lock: demo-lock
      env:
        B: toolset
    tools:
      - name: demo_echo
        description: Echo the given text back, used to verify the MCP pipeline.
        annotations: {read_only: true}
        timeout: 5s
        env:
          A: tool
        params:
          - name: text
            type: string
            free_text: true
            description: text to echo
          - name: times
            type: integer
            required: false
            default: 1
            minimum: 1
            maximum: 3
            description: repeat count
          - name: mode
            type: string
            enum: [plain, upper]
            required: false
            description: output mode
        run:
          type: shell
          script: |
            echo "{{.vars.greeting}}" "$@"
          args: ["{{.params.text}}", "{{if .params.mode}}--mode={{.params.mode}}{{end}}"]
`

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func load(t *testing.T, content string, opts Options) *Resolved {
	t.Helper()
	p := writeFile(t, t.TempDir(), "mcp_tools.yaml", content)
	res, err := Load(p, opts)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return res
}

func codes(res *Resolved) map[string]int {
	m := map[string]int{}
	for _, i := range res.Issues {
		m[i.Code]++
	}
	return m
}

func TestLoadValid(t *testing.T) {
	res := load(t, validTools, Options{})
	if res.HasErrors() {
		t.Fatalf("unexpected issues: %v", res.Issues)
	}
	if len(res.Tools) != 1 {
		t.Fatalf("tools = %d", len(res.Tools))
	}
	td := res.Tools[0]
	if td.Timeout != 5*time.Second {
		t.Errorf("timeout = %s", td.Timeout)
	}
	if td.Lock != "demo-lock" {
		t.Errorf("lock = %q", td.Lock)
	}
	if td.Env["A"] != "tool" || td.Env["B"] != "toolset" {
		t.Errorf("env = %v", td.Env)
	}
	if !strings.Contains(td.Script, `echo "hello" "$@"`) {
		t.Errorf("script vars not rendered: %q", td.Script)
	}
	if td.Path != "/bin/sh" || len(td.ArgTmpls) != 2 {
		t.Errorf("path = %q, args = %d", td.Path, len(td.ArgTmpls))
	}
	home, _ := os.UserHomeDir()
	if td.Cwd != home {
		t.Errorf("cwd = %q", td.Cwd)
	}
	s := res.Server
	if s.Addr != DefaultAddr || s.Endpoint != DefaultEndpoint || s.MaxConcurrency != DefaultMaxConcurrency || s.AuditLog == "" {
		t.Errorf("server defaults = %+v", s)
	}
}

func TestSchema(t *testing.T) {
	res := load(t, validTools, Options{})
	raw, err := json.Marshal(res.Tools[0].InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	for _, want := range []string{
		`"type":"object"`,
		`"required":["text"]`,
		`"additionalProperties":false`,
		`"default":1`,
		`"enum":["plain","upper"]`,
		`"maxLength":4096`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("schema missing %s: %s", want, got)
		}
	}
	// 属性顺序与声明顺序一致
	if i, j := strings.Index(got, `"text"`), strings.Index(got, `"times"`); i < 0 || j < i {
		t.Errorf("property order wrong: %s", got)
	}

	v := res.Tools[0].Validator
	ok := map[string]any{"text": "x", "times": float64(2)}
	if err := v.Validate(ok); err != nil {
		t.Errorf("valid args rejected: %v", err)
	}
	for _, bad := range []map[string]any{
		{},
		{"text": "x", "times": float64(9)},
		{"text": "x", "mode": "other"},
		{"text": "x", "extra": "y"},
	} {
		if err := v.Validate(bad); err == nil {
			t.Errorf("invalid args accepted: %v", bad)
		}
	}
}

func TestRules(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		code string
	}{
		{"E1 version", `version: 2`, "E1"},
		{"E2 tool name", tool(`name: Bad-Name`, ``), "E2"},
		{"E2 duplicate", `version: 1
toolsets:
  - name: a
    tools:
      - {name: dup, description: "a long enough description here", annotations: {}, run: {type: exec, command: /bin/echo}}
      - {name: dup, description: "a long enough description here", annotations: {}, run: {type: exec, command: /bin/echo}}`, "E2"},
		{"E3 description", tool(`name: t1`, ``), "E3"},
		{"E3 param description", tool(`name: t1
        description: a long enough description here`, `
        params:
          - {name: p, type: string, free_text: true}`), "E3"},
		{"E4 script params", shellTool(`echo {{.params.p}}`, `[]`), "E4"},
		{"E5 string constraint", tool(`name: t1
        description: a long enough description here`, `
        params:
          - {name: p, type: string, description: x}`), "E5"},
		{"E6 undeclared param", shellTool(`echo`, `["{{.params.nope}}"]`), "E6"},
		{"E6 undefined var", shellTool(`echo {{.vars.nope}}`, `[]`), "E6"},
		{"E6 unknown root", shellTool(`echo`, `["{{index .args 0}}"]`), "E6"},
		{"E7 command", `version: 1
toolsets:
  - name: a
    tools:
      - {name: t1, description: "a long enough description here", annotations: {}, run: {type: exec, command: ./missing.sh}}`, "E7"},
		{"E8 addr", `version: 1
server: {addr: "0.0.0.0:8765"}`, "E8"},
		{"E9 timeout", `version: 1
defaults: {timeout: 20m}`, ""},
		{"E10 type", tool(`name: t1
        description: a long enough description here`, `
        params:
          - {name: p, type: array, description: x}`), "E10"},
		{"E10 default", tool(`name: t1
        description: a long enough description here`, `
        params:
          - {name: p, type: integer, default: abc, description: x}`), "E10"},
		{"E11 run type", `version: 1
toolsets:
  - name: a
    tools:
      - {name: t1, description: "a long enough description here", annotations: {}, run: {type: http}}`, "E11"},
		{"E12 output format", `version: 1
toolsets:
  - name: a
    tools:
      - {name: t1, description: "a long enough description here", annotations: {}, output: {format: xml}, run: {type: exec, command: /bin/echo}}`, "E12"},
		{"W1 short description", tool(`name: t1
        description: short`, ``), "W1"},
		{"W2 annotations", `version: 1
toolsets:
  - name: a
    tools:
      - {name: t1, description: "a long enough description here", run: {type: exec, command: /bin/echo}}`, "W2"},
		{"W3 interactive", shellTool(`read -r x </dev/tty`, `[]`), "W3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := load(t, tc.yaml, Options{})
			if tc.code == "" {
				return
			}
			if codes(res)[tc.code] == 0 {
				t.Errorf("expected %s, got %v", tc.code, res.Issues)
			}
		})
	}
}

// 默认值中的非法 timeout 只在被工具继承时报错
func TestTimeoutInherited(t *testing.T) {
	res := load(t, `version: 1
defaults: {timeout: 20m}
toolsets:
  - name: a
    tools:
      - {name: t1, description: "a long enough description here", annotations: {}, run: {type: exec, command: /bin/echo}}`, Options{})
	if codes(res)["E9"] == 0 {
		t.Errorf("expected E9, got %v", res.Issues)
	}
}

func TestToken(t *testing.T) {
	t.Setenv("SL_TEST_TOKEN", "secret")
	res := load(t, `version: 1
server: {addr: "0.0.0.0:8765", auth: {token: "${SL_TEST_TOKEN}"}}`, Options{})
	if res.HasErrors() || res.Server.Token != "secret" {
		t.Errorf("token = %q, issues = %v", res.Server.Token, res.Issues)
	}
	res = load(t, `version: 1`, Options{Addr: ":9000"})
	if codes(res)["E8"] == 0 {
		t.Errorf("--addr override must be checked, issues = %v", res.Issues)
	}
}

// env_files 中的值可以用于展开 token，且优先于进程环境
func TestEnvFilesExpansion(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, ".env", "SL_TEST_TOKEN=from-file\n")
	t.Setenv("SL_TEST_TOKEN", "from-process")
	p := writeFile(t, dir, "mcp_tools.yaml", `version: 1
env_files: [.env]
server: {auth: {token: "${SL_TEST_TOKEN}"}}`)
	res, err := Load(p, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Server.Token != "from-file" {
		t.Errorf("token = %q", res.Server.Token)
	}
	if res.EnvFiles[0] != filepath.Join(dir, ".env") {
		t.Errorf("env_files = %v", res.EnvFiles)
	}
}

func TestToolsetsFilter(t *testing.T) {
	y := `version: 1
toolsets:
  - name: a
    tools:
      - {name: ta, description: "a long enough description here", annotations: {}, run: {type: exec, command: /bin/echo}}
  - name: b
    enabled: false
    tools:
      - {name: tb, description: "a long enough description here", annotations: {}, run: {type: exec, command: ./missing}}`
	res := load(t, y, Options{})
	if res.HasErrors() || len(res.Tools) != 1 || res.Tools[0].Name != "ta" {
		t.Errorf("default: tools = %d, issues = %v", len(res.Tools), res.Issues)
	}
	// --toolsets 优先于 enabled；启用后才检查命令是否存在
	res = load(t, y, Options{Toolsets: []string{"b"}})
	if codes(res)["E7"] == 0 {
		t.Errorf("expected E7 for enabled toolset b, issues = %v", res.Issues)
	}
	res = load(t, y, Options{Toolsets: []string{"zzz"}})
	if codes(res)["E12"] == 0 {
		t.Errorf("expected E12 for unknown toolset, issues = %v", res.Issues)
	}
}

func TestImports(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "sub/tool.sh", "#!/bin/sh\necho hi\n")
	if err := os.Chmod(filepath.Join(dir, "sub/tool.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "sub/extra.yaml", `vars: {v: imported, w: imported}
toolsets:
  - name: extra
    tools:
      - {name: t_extra, description: "a long enough description here", annotations: {}, run: {type: exec, command: ./tool.sh}}`)
	p := writeFile(t, dir, "mcp_tools.yaml", `version: 1
imports: [sub/extra.yaml]
vars: {v: main}`)
	res, err := Load(p, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.HasErrors() {
		t.Fatalf("issues: %v", res.Issues)
	}
	if res.Vars["v"] != "main" || res.Vars["w"] != "imported" {
		t.Errorf("vars = %v", res.Vars)
	}
	td := res.Tools[0]
	if td.Path != filepath.Join(dir, "sub/tool.sh") || td.Dir != filepath.Join(dir, "sub") {
		t.Errorf("path = %q, dir = %q", td.Path, td.Dir)
	}

	// 循环导入
	writeFile(t, dir, "a.yaml", "imports: [b.yaml]\n")
	writeFile(t, dir, "b.yaml", "imports: [a.yaml]\n")
	p = writeFile(t, dir, "cycle.yaml", "version: 1\nimports: [a.yaml]\n")
	if _, err := Load(p, Options{}); err == nil || !strings.Contains(err.Error(), "circular") {
		t.Errorf("expected circular import error, got %v", err)
	}

	// 被导入文件不允许出现 server
	writeFile(t, dir, "srv.yaml", "server: {name: x}\n")
	p = writeFile(t, dir, "main2.yaml", "version: 1\nimports: [srv.yaml]\n")
	res, err = Load(p, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if codes(res)["E12"] == 0 {
		t.Errorf("expected E12, got %v", res.Issues)
	}
}

func TestUnknownField(t *testing.T) {
	p := writeFile(t, t.TempDir(), "mcp_tools.yaml", "version: 1\nservre: {}\n")
	if _, err := Load(p, Options{}); err == nil {
		t.Error("expected strict decoding error for unknown field")
	}
}

// tool 生成一个只有 exec 运行定义的工具，head 为工具的前几个字段
func tool(head, tail string) string {
	return `version: 1
toolsets:
  - name: a
    tools:
      - ` + head + `
        annotations: {}` + tail + `
        run: {type: exec, command: /bin/echo}`
}

func shellTool(script, args string) string {
	return `version: 1
toolsets:
  - name: a
    tools:
      - name: t1
        description: a long enough description here
        annotations: {}
        params:
          - {name: p, type: string, free_text: true, description: x}
        run:
          type: shell
          script: '` + script + `'
          args: ` + args
}
