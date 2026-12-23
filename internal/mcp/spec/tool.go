package spec

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"
	"time"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
)

var (
	paramNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	// 脚本中常见的交互特征，命中时给出 W3 警告
	interactiveRe = regexp.MustCompile(`/dev/tty|\bpbpaste\b|\bpbcopy\b|(^|[;&|\s])open\s|(^|[;&|\s])read\s`)
	paramTypes    = map[string]bool{"string": true, "integer": true, "number": true, "boolean": true}
)

// effective 是逐层合并后的工具运行参数
type effective struct {
	timeout   *string
	cwd       *string
	env       map[string]string
	lock      *string
	format    string
	maxBytes  *int
	stripANSI *bool
}

func (e *effective) apply(d *Defaults) {
	if d == nil {
		return
	}
	if d.Timeout != nil {
		e.timeout = d.Timeout
	}
	if d.Cwd != nil {
		e.cwd = d.Cwd
	}
	if d.Lock != nil {
		e.lock = d.Lock
	}
	for k, v := range d.Env {
		e.env[k] = v
	}
	if o := d.Output; o != nil {
		if o.Format != "" {
			e.format = o.Format
		}
		if o.MaxBytes != nil {
			e.maxBytes = o.MaxBytes
		}
		if o.StripANSI != nil {
			e.stripANSI = o.StripANSI
		}
	}
}

// linkTool 校验并编译单个工具；enabled 为 false 时仍做结构校验，但跳过依赖本机环境的命令检查（E7）
func (l *linker) linkTool(ts *Toolset, t *Tool, enabled bool) *ToolDef {
	where := fmt.Sprintf("toolsets[%s].tools[%s]", ts.Name, t.Name)
	errCount := len(l.res.Issues)

	if !nameRe.MatchString(t.Name) {
		l.errorf("E2", where, "invalid tool name %q, want %s", t.Name, nameRe)
	}
	desc := strings.TrimSpace(t.Description)
	if desc == "" {
		l.errorf("E3", where, "description is required")
	} else if utf8.RuneCountInString(desc) < 20 {
		l.warnf("W1", where, "description is shorter than 20 characters")
	}
	if t.Annotations == nil {
		l.warnf("W2", where, "annotations not set (read_only / destructive / idempotent / open_world)")
	}

	def := &ToolDef{
		Name:        t.Name,
		Title:       t.Title,
		Description: desc,
		Toolset:     ts.Name,
		Dir:         ts.dir,
		Annotations: t.Annotations,
		Params:      t.Params,
	}

	l.linkParams(def, where)

	eff := effective{env: map[string]string{}}
	eff.apply(l.defaults)
	eff.apply(ts.Defaults)
	eff.apply(&t.Defaults)
	l.linkRuntime(def, &eff, where)
	l.linkRun(def, &t.Run, where, enabled)

	if hasNewErrors(l.res.Issues[errCount:]) {
		return nil
	}
	return def
}

func hasNewErrors(issues []Issue) bool {
	for _, i := range issues {
		if i.Level == LevelError {
			return true
		}
	}
	return false
}

func (l *linker) linkParams(def *ToolDef, where string) {
	seen := map[string]bool{}
	ok := true
	for _, p := range def.Params {
		pw := where + ".params[" + p.Name + "]"
		if !paramNameRe.MatchString(p.Name) {
			l.errorf("E2", pw, "invalid param name %q, want %s", p.Name, paramNameRe)
			ok = false
		}
		if seen[p.Name] {
			l.errorf("E2", pw, "duplicate param name %q", p.Name)
			ok = false
		}
		seen[p.Name] = true
		if strings.TrimSpace(p.Description) == "" {
			l.errorf("E3", pw, "description is required")
		}
		if !paramTypes[p.Type] {
			l.errorf("E10", pw, "unsupported type %q, want string / integer / number / boolean", p.Type)
			ok = false
			continue
		}
		if p.Type == "string" && len(p.Enum) == 0 && p.Pattern == "" && !p.FreeText {
			l.errorf("E5", pw, "string param needs enum, pattern, or free_text: true")
		}
		if p.Pattern != "" {
			if p.Type != "string" {
				l.errorf("E10", pw, "pattern only applies to string params")
				ok = false
			} else if _, err := regexp.Compile(anchor(p.Pattern)); err != nil {
				l.errorf("E10", pw, "invalid pattern: %v", err)
				ok = false
			}
		}
	}
	if !ok {
		return
	}

	schema, err := buildSchema(def.Params)
	if err != nil {
		l.errorf("E10", where+".params", "%v", err)
		return
	}
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{ValidateDefaults: true})
	if err != nil {
		l.errorf("E10", where+".params", "invalid param definition: %v", err)
		return
	}
	def.InputSchema = schema
	def.Validator = resolved
}

func (l *linker) linkRuntime(def *ToolDef, eff *effective, where string) {
	def.Timeout = DefaultTimeout
	if eff.timeout != nil {
		d, err := time.ParseDuration(*eff.timeout)
		switch {
		case err != nil:
			l.errorf("E9", where, "invalid timeout %q: %v", *eff.timeout, err)
		case d <= 0 || d > MaxTimeout:
			l.errorf("E9", where, "timeout must be in (0, %s], got %s", MaxTimeout, d)
		default:
			def.Timeout = d
		}
	}

	cwd := "~"
	if eff.cwd != nil {
		cwd = l.expand(*eff.cwd)
	}
	def.Cwd = resolvePath(def.Dir, cwd)
	if eff.lock != nil {
		def.Lock = *eff.lock
	}
	def.Env = make(map[string]string, len(eff.env))
	for k, v := range eff.env {
		def.Env[k] = l.expand(v)
	}

	def.Output = OutputConf{Format: "text", MaxBytes: DefaultMaxBytes, StripANSI: true}
	if eff.format != "" {
		def.Output.Format = eff.format
	}
	if def.Output.Format != "text" && def.Output.Format != "json" {
		l.errorf("E12", where+".output.format", "must be text or json, got %q", def.Output.Format)
	}
	if eff.maxBytes != nil {
		if *eff.maxBytes <= 0 {
			l.errorf("E12", where+".output.max_bytes", "must be > 0, got %d", *eff.maxBytes)
		}
		def.Output.MaxBytes = *eff.maxBytes
	}
	if eff.stripANSI != nil {
		def.Output.StripANSI = *eff.stripANSI
	}
}

func (l *linker) linkRun(def *ToolDef, r *Run, where string, checkCommand bool) {
	rw := where + ".run"
	def.RunType = r.Type
	declared := map[string]bool{}
	for _, p := range def.Params {
		declared[p.Name] = true
	}

	switch r.Type {
	case "exec":
		if r.Command == "" {
			l.errorf("E11", rw, "exec requires command")
			return
		}
		if r.Script != "" || r.Interpreter != "" {
			l.errorf("E11", rw, "exec does not accept script or interpreter")
		}
		cmd, ok := l.renderStatic(r.Command, rw+".command", "command")
		if !ok {
			return
		}
		def.Path = l.lookupCommand(cmd, def.Dir, rw+".command", checkCommand)
	case "shell":
		if r.Script == "" {
			l.errorf("E11", rw, "shell requires script")
			return
		}
		if r.Command != "" {
			l.errorf("E11", rw, "shell does not accept command, use interpreter to choose the shell")
		}
		interp := r.Interpreter
		if interp == "" {
			interp = DefaultInterpreter
		}
		def.Path = l.lookupCommand(interp, def.Dir, rw+".interpreter", checkCommand)
		if script, ok := l.renderStatic(r.Script, rw+".script", "script"); ok {
			def.Script = script
			if interactiveRe.MatchString(script) {
				l.warnf("W3", rw+".script", "script looks interactive (/dev/tty, pbpaste, pbcopy, open, read); tools run without a terminal")
			}
		}
	default:
		l.errorf("E11", rw, "type must be exec or shell, got %q", r.Type)
		return
	}

	for i, a := range r.Args {
		aw := fmt.Sprintf("%s.args[%d]", rw, i)
		tmpl, err := template.New(aw).Option("missingkey=error").Parse(a)
		if err != nil {
			l.errorf("E6", aw, "template error: %v", err)
			continue
		}
		for _, ref := range collectRefs(tmpl) {
			l.checkRef(ref, declared, aw)
		}
		def.ArgTmpls = append(def.ArgTmpls, tmpl)
	}
}

// renderStatic 渲染只允许引用 .vars 的模板（脚本正文、命令路径）；引用 .params 记为 E4
func (l *linker) renderStatic(src, where, what string) (string, bool) {
	tmpl, err := template.New(where).Option("missingkey=error").Parse(src)
	if err != nil {
		l.errorf("E6", where, "template error: %v", err)
		return "", false
	}
	ok := true
	for _, ref := range collectRefs(tmpl) {
		if ref.root == "params" {
			l.errorf("E4", where, "%s must not reference .params; pass params via run.args ($1..$n) or $SL_ARG_<NAME>", what)
			ok = false
			continue
		}
		if !l.checkRef(ref, nil, where) {
			ok = false
		}
	}
	if !ok {
		return "", false
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, map[string]any{"vars": l.res.Vars}); err != nil {
		l.errorf("E6", where, "render error: %v", err)
		return "", false
	}
	return buf.String(), true
}

// checkRef 检查模板引用是否指向已声明的参数或已定义的 var；declared 为 nil 表示不允许引用参数
func (l *linker) checkRef(r ref, declared map[string]bool, where string) bool {
	if !r.inScope {
		return true
	}
	switch r.root {
	case "params":
		if declared == nil {
			return false
		}
		if r.key == "" {
			l.errorf("E6", where, "reference a specific param, e.g. {{.params.name}}")
			return false
		}
		if !declared[r.key] {
			l.errorf("E6", where, "undeclared param %q", r.key)
			return false
		}
	case "vars":
		if r.key == "" {
			l.errorf("E6", where, "reference a specific var, e.g. {{.vars.name}}")
			return false
		}
		if _, ok := l.res.Vars[r.key]; !ok {
			l.errorf("E6", where, "undefined var %q", r.key)
			return false
		}
	default:
		l.errorf("E6", where, "unknown template field .%s, only .params and .vars are available", r.root)
		return false
	}
	return true
}

// lookupCommand 解析命令路径：含 / 的按定义文件目录解析，否则在 PATH 中查找
func (l *linker) lookupCommand(name, dir, where string, check bool) string {
	if strings.Contains(name, "/") || strings.HasPrefix(name, "~") {
		p := resolvePath(dir, name)
		if check {
			fi, err := os.Stat(p)
			if err != nil {
				l.errorf("E7", where, "command not found: %s", p)
			} else if fi.IsDir() || fi.Mode()&0o111 == 0 {
				l.errorf("E7", where, "command is not executable: %s", p)
			}
		}
		return p
	}
	p, err := exec.LookPath(name)
	if err != nil {
		if check {
			l.errorf("E7", where, "command %q not found in PATH", name)
		}
		return name
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return p
}

func anchor(pattern string) string {
	return "^(?:" + pattern + ")$"
}

// buildSchema 由参数列表生成 inputSchema：对象类型、属性按声明顺序、禁止额外属性
func buildSchema(params []Param) (*jsonschema.Schema, error) {
	s := &jsonschema.Schema{
		Type:                 "object",
		Properties:           map[string]*jsonschema.Schema{},
		AdditionalProperties: &jsonschema.Schema{Not: &jsonschema.Schema{}},
	}
	for _, p := range params {
		ps := &jsonschema.Schema{
			Type:        p.Type,
			Description: strings.TrimSpace(p.Description),
			Minimum:     p.Minimum,
			Maximum:     p.Maximum,
		}
		if p.Type == "string" {
			ps.MinLength = p.MinLength
			maxLen := DefaultStringMaxLength
			if p.MaxLength != nil {
				maxLen = *p.MaxLength
			}
			ps.MaxLength = &maxLen
			if p.Pattern != "" {
				ps.Pattern = anchor(p.Pattern)
			}
		}
		if len(p.Enum) > 0 {
			enum, err := normalizeJSON(p.Enum)
			if err != nil {
				return nil, fmt.Errorf("param %s enum: %w", p.Name, err)
			}
			ps.Enum = enum.([]any)
		}
		if p.Default != nil {
			raw, err := json.Marshal(p.Default)
			if err != nil {
				return nil, fmt.Errorf("param %s default: %w", p.Name, err)
			}
			ps.Default = raw
		}
		s.Properties[p.Name] = ps
		s.PropertyOrder = append(s.PropertyOrder, p.Name)
		if p.IsRequired() {
			s.Required = append(s.Required, p.Name)
		}
	}
	return s, nil
}

// normalizeJSON 经 JSON 往返，把 YAML 解出的 int 等类型统一成与请求参数一致的 JSON 类型
func normalizeJSON(v any) (any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out any
	err = json.Unmarshal(raw, &out)
	return out, err
}
