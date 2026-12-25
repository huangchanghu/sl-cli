package spec

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"sl-cli/internal/dotenv"
)

// Options 是命令行对加载过程的覆盖
type Options struct {
	Addr     string   // 非空时覆盖 server.addr
	Toolsets []string // 非空时只启用这些 toolset，优先级高于 enabled
}

var nameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}$`)

type loadedFile struct {
	path string
	dir  string
	file *File
	main bool
}

// Load 加载 tools 文件（含 imports）并完成合并、编译与校验。
// 文件读取或 YAML 解析失败时返回 error；规则校验问题记录在 Resolved.Issues 中，由调用方决定是否继续。
func Load(path string, opts Options) (*Resolved, error) {
	abs, err := filepath.Abs(expandHome(path))
	if err != nil {
		return nil, err
	}
	var files []loadedFile
	if err := loadRecursive(abs, true, map[string]bool{}, &files); err != nil {
		return nil, err
	}

	l := &linker{res: &Resolved{Path: abs, Vars: map[string]string{}}, opts: opts}
	l.link(files)
	return l.res, nil
}

// loadRecursive 先加载 imports 再加载自身，与 CLI 配置的合并顺序一致
func loadRecursive(path string, main bool, visited map[string]bool, out *[]loadedFile) error {
	if visited[path] {
		return fmt.Errorf("circular or duplicate import: %s", path)
	}
	visited[path] = true

	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read tools file: %w", err)
	}
	var f File
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("parse %s: %w", path, err)
	}

	dir := filepath.Dir(path)
	for _, imp := range f.Imports {
		p := resolvePath(dir, imp)
		if err := loadRecursive(p, false, visited, out); err != nil {
			return err
		}
	}
	*out = append(*out, loadedFile{path: path, dir: dir, file: &f, main: main})
	return nil
}

type linker struct {
	res      *Resolved
	opts     Options
	fileEnv  map[string]string
	defaults *Defaults
	toolsets []Toolset
}

func (l *linker) errorf(code, where, format string, args ...any) {
	l.res.Issues = append(l.res.Issues, Issue{Level: LevelError, Code: code, Where: where, Msg: fmt.Sprintf(format, args...)})
}

func (l *linker) warnf(code, where, format string, args ...any) {
	l.res.Issues = append(l.res.Issues, Issue{Level: LevelWarning, Code: code, Where: where, Msg: fmt.Sprintf(format, args...)})
}

// expand 展开 ${VAR}：env_files 中的值优先于进程环境，与工具执行时的环境优先级一致
func (l *linker) expand(s string) string {
	return os.Expand(s, func(k string) string {
		if v, ok := l.fileEnv[k]; ok {
			return v
		}
		return os.Getenv(k)
	})
}

func (l *linker) link(files []loadedFile) {
	var mainFile *File
	for _, lf := range files {
		f := lf.file
		where := lf.path
		if lf.main {
			mainFile = f
			if f.Version != SupportedVersion {
				l.errorf("E1", where, "version must be %d, got %d", SupportedVersion, f.Version)
			}
		} else {
			if f.Version != 0 && f.Version != SupportedVersion {
				l.errorf("E1", where, "version must be %d, got %d", SupportedVersion, f.Version)
			}
			if f.Server != nil || f.Defaults != nil {
				l.errorf("E12", where, "imported file must not contain server or defaults")
			}
		}
		for _, p := range f.EnvFiles {
			l.res.EnvFiles = append(l.res.EnvFiles, resolvePath(lf.dir, os.ExpandEnv(p)))
		}
		for _, ts := range f.Toolsets {
			ts.dir = lf.dir
			l.toolsets = append(l.toolsets, ts)
		}
	}

	env, err := dotenv.Read(l.res.EnvFiles...)
	if err != nil {
		l.errorf("E12", "env_files", "%v", err)
	}
	l.fileEnv = env

	// vars 后加载的覆盖先加载的，主文件最后加载
	for _, lf := range files {
		for k, v := range lf.file.Vars {
			l.res.Vars[k] = l.expand(v)
		}
	}

	l.defaults = mainFile.Defaults
	l.linkServer(mainFile.Server, filepath.Dir(l.res.Path))
	l.linkToolsets()
}

func (l *linker) linkServer(s *Server, dir string) {
	if s == nil {
		s = &Server{}
	}
	conf := ServerConf{
		Name:           s.Name,
		Instructions:   s.Instructions,
		Addr:           l.expand(s.Addr),
		Endpoint:       l.expand(s.Path),
		Token:          l.expand(s.Auth.Token),
		MaxConcurrency: s.MaxConcurrency,
	}
	if conf.Name == "" {
		conf.Name = DefaultServerName
	}
	if l.opts.Addr != "" {
		conf.Addr = l.opts.Addr
	}
	if conf.Addr == "" {
		conf.Addr = DefaultAddr
	}
	if conf.Endpoint == "" {
		conf.Endpoint = DefaultEndpoint
	}
	if conf.MaxConcurrency == 0 {
		conf.MaxConcurrency = DefaultMaxConcurrency
	}
	if s.AuditLog == nil {
		conf.AuditLog = defaultAuditLog()
	} else if v := l.expand(*s.AuditLog); v != "" {
		conf.AuditLog = resolvePath(dir, v)
	}
	for _, o := range s.AllowedOrigins {
		o = l.expand(o)
		u, err := url.Parse(o)
		if err != nil || u.Scheme == "" || u.Host == "" {
			l.errorf("E12", "server.allowed_origins", "invalid origin %q, want scheme://host[:port]", o)
			continue
		}
		conf.AllowedOrigins = append(conf.AllowedOrigins, strings.ToLower(u.Scheme+"://"+u.Host))
	}

	host, _, err := net.SplitHostPort(conf.Addr)
	if err != nil {
		l.errorf("E12", "server.addr", "invalid listen address %q: %v", conf.Addr, err)
	} else if !IsLoopbackHost(host) && conf.Token == "" {
		l.errorf("E8", "server.addr", "listening on non-loopback address %q requires server.auth.token", conf.Addr)
	}
	if !strings.HasPrefix(conf.Endpoint, "/") {
		l.errorf("E12", "server.path", "path must start with '/', got %q", conf.Endpoint)
	}
	if conf.MaxConcurrency < 1 {
		l.errorf("E12", "server.max_concurrency", "must be >= 1, got %d", conf.MaxConcurrency)
	}
	l.res.Server = conf
}

func (l *linker) linkToolsets() {
	active := map[string]bool{}
	for _, n := range l.opts.Toolsets {
		active[n] = true
	}
	tsNames := map[string]bool{}
	toolNames := map[string]bool{}
	promptNames := map[string]bool{}

	for _, ts := range l.toolsets {
		where := "toolsets[" + ts.Name + "]"
		if !nameRe.MatchString(ts.Name) {
			l.errorf("E2", where, "invalid toolset name %q, want %s", ts.Name, nameRe)
		}
		if tsNames[ts.Name] {
			l.errorf("E2", where, "duplicate toolset name %q", ts.Name)
		}
		tsNames[ts.Name] = true

		enabled := ts.Enabled == nil || *ts.Enabled
		if len(l.opts.Toolsets) > 0 {
			enabled = active[ts.Name]
		}
		if len(ts.Tools) == 0 && len(ts.Prompts) == 0 {
			l.errorf("E13", where, "toolset needs tools or prompts")
		}
		for i := range ts.Tools {
			t := &ts.Tools[i]
			if toolNames[t.Name] {
				l.errorf("E2", where+".tools["+t.Name+"]", "duplicate tool name %q", t.Name)
			}
			toolNames[t.Name] = true
			if def := l.linkTool(&ts, t, enabled); def != nil && enabled {
				l.res.Tools = append(l.res.Tools, def)
			}
		}
		for i := range ts.Prompts {
			p := &ts.Prompts[i]
			if promptNames[p.Name] {
				l.errorf("E2", where+".prompts["+p.Name+"]", "duplicate prompt name %q", p.Name)
			}
			promptNames[p.Name] = true
			if def := l.linkPrompt(&ts, p); def != nil && enabled {
				l.res.Prompts = append(l.res.Prompts, def)
			}
		}
	}

	for _, n := range l.opts.Toolsets {
		if !tsNames[n] {
			l.errorf("E12", "--toolsets", "unknown toolset %q", n)
		}
	}
	if n := len(l.res.Tools); n > MaxToolsWarning {
		l.warnf("W4", "toolsets", "%d tools exposed (> %d), consider splitting toolsets to save agent context", n, MaxToolsWarning)
	}
}

// IsLoopbackHost 判断监听或请求的 host 是否为 loopback；空串与 0.0.0.0、:: 表示监听全部地址，不算 loopback
func IsLoopbackHost(host string) bool {
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[1:])
		}
	}
	return p
}

// resolvePath 展开 ~，相对路径按 dir 解析为绝对路径
func resolvePath(dir, p string) string {
	p = expandHome(p)
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	return filepath.Clean(p)
}
