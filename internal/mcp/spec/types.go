// Package spec 定义 MCP tools 文件的结构，负责加载、默认值合并、模板编译与校验。
// 规范见文档《MCP工具配置规范》。
package spec

import (
	"fmt"
	"os"
	"path/filepath"
	"text/template"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
)

// 内置默认值
const (
	SupportedVersion       = 1
	DefaultServerName      = "sl-cli"
	DefaultAddr            = "127.0.0.1:8765"
	DefaultEndpoint        = "/mcp"
	DefaultMaxConcurrency  = 4
	DefaultTimeout         = 60 * time.Second
	MaxTimeout             = 10 * time.Minute
	DefaultMaxBytes        = 65536
	DefaultStringMaxLength = 4096
	DefaultInterpreter     = "/bin/sh"
	MaxToolsWarning        = 30
)

// DefaultPath 返回默认的 tools 文件路径 ~/.config/sl-cli/mcp_tools.yaml
func DefaultPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "sl-cli", "mcp_tools.yaml")
}

func defaultAuditLog() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "sl-cli", "logs", "mcp-audit.jsonl")
}

// ================= YAML 原始结构 =================

// File 是单个 tools 文件的原始结构
type File struct {
	Version  int               `yaml:"version"`
	Server   *Server           `yaml:"server"`
	EnvFiles []string          `yaml:"env_files"`
	Vars     map[string]string `yaml:"vars"`
	Defaults *Defaults         `yaml:"defaults"`
	Imports  []string          `yaml:"imports"`
	Toolsets []Toolset         `yaml:"toolsets"`
}

type Server struct {
	Name           string   `yaml:"name"`
	Instructions   string   `yaml:"instructions"`
	Addr           string   `yaml:"addr"`
	Path           string   `yaml:"path"`
	Auth           Auth     `yaml:"auth"`
	AllowedOrigins []string `yaml:"allowed_origins"`
	MaxConcurrency int      `yaml:"max_concurrency"`
	AuditLog       *string  `yaml:"audit_log"`
}

type Auth struct {
	Token string `yaml:"token"`
}

// Defaults 可出现在顶层 defaults、toolset.defaults 与工具本身，就近覆盖；指针用于区分未设置与零值
type Defaults struct {
	Timeout *string           `yaml:"timeout"`
	Cwd     *string           `yaml:"cwd"`
	Env     map[string]string `yaml:"env"`
	Lock    *string           `yaml:"lock"`
	Output  *Output           `yaml:"output"`
}

type Output struct {
	Format    string `yaml:"format"`
	MaxBytes  *int   `yaml:"max_bytes"`
	StripANSI *bool  `yaml:"strip_ansi"`
}

type Toolset struct {
	Name        string    `yaml:"name"`
	Description string    `yaml:"description"`
	Enabled     *bool     `yaml:"enabled"`
	Defaults    *Defaults `yaml:"defaults"`
	Tools       []Tool    `yaml:"tools"`
	Prompts     []Prompt  `yaml:"prompts"`

	dir string // 定义该 toolset 的文件所在目录
}

type Tool struct {
	Name        string       `yaml:"name"`
	Title       string       `yaml:"title"`
	Description string       `yaml:"description"`
	Annotations *Annotations `yaml:"annotations"`
	Params      []Param      `yaml:"params"`
	Run         Run          `yaml:"run"`
	Defaults    `yaml:",inline"`
}

type Annotations struct {
	ReadOnly    *bool `yaml:"read_only"`
	Destructive *bool `yaml:"destructive"`
	Idempotent  *bool `yaml:"idempotent"`
	OpenWorld   *bool `yaml:"open_world"`
}

type Param struct {
	Name        string   `yaml:"name"`
	Type        string   `yaml:"type"`
	Description string   `yaml:"description"`
	Required    *bool    `yaml:"required"`
	Default     any      `yaml:"default"`
	Enum        []any    `yaml:"enum"`
	Pattern     string   `yaml:"pattern"`
	MinLength   *int     `yaml:"min_length"`
	MaxLength   *int     `yaml:"max_length"`
	Minimum     *float64 `yaml:"minimum"`
	Maximum     *float64 `yaml:"maximum"`
	FreeText    bool     `yaml:"free_text"`
	Sensitive   bool     `yaml:"sensitive"`
}

// IsRequired 未显式声明 required 且没有 default 时视为必填
func (p Param) IsRequired() bool {
	if p.Required != nil {
		return *p.Required
	}
	return p.Default == nil
}

type Prompt struct {
	Name        string          `yaml:"name"`
	Title       string          `yaml:"title"`
	Description string          `yaml:"description"`
	Params      []PromptParam   `yaml:"params"`
	Template    string          `yaml:"template"`
	Messages    []PromptMessage `yaml:"messages"`
}

// PromptParam 是 prompt 的参数；MCP 中 prompt 参数只有字符串类型
type PromptParam struct {
	Name        string   `yaml:"name"`
	Description string   `yaml:"description"`
	Required    *bool    `yaml:"required"`
	Default     *string  `yaml:"default"`
	Enum        []string `yaml:"enum"`
}

// IsRequired 未显式声明 required 且没有 default 时视为必填
func (p PromptParam) IsRequired() bool {
	if p.Required != nil {
		return *p.Required
	}
	return p.Default == nil
}

type PromptMessage struct {
	Role string `yaml:"role"`
	Text string `yaml:"text"`
}

type Run struct {
	Type        string   `yaml:"type"`
	Command     string   `yaml:"command"`
	Interpreter string   `yaml:"interpreter"`
	Script      string   `yaml:"script"`
	Args        []string `yaml:"args"`
}

// ================= 合并、编译后的结构 =================

// Resolved 是加载结果，runner 与 server 只依赖它
type Resolved struct {
	Path     string // 主文件绝对路径
	Server   ServerConf
	EnvFiles []string
	Vars     map[string]string
	Tools    []*ToolDef // 保持文件顺序，已按 enabled 与 --toolsets 过滤
	Prompts  []*PromptDef
	Issues   []Issue
}

type ServerConf struct {
	Name           string
	Instructions   string
	Addr           string
	Endpoint       string
	Token          string
	AllowedOrigins []string
	MaxConcurrency int
	AuditLog       string // 为空表示关闭审计
}

type OutputConf struct {
	Format    string // text | json
	MaxBytes  int
	StripANSI bool
}

type ToolDef struct {
	Name        string
	Title       string
	Description string
	Toolset     string
	Dir         string // 定义该工具的文件所在目录，作为 SL_TOOLS_DIR
	Annotations *Annotations
	Params      []Param
	InputSchema *jsonschema.Schema
	Validator   *jsonschema.Resolved
	RunType     string // exec | shell
	Path        string // exec 为命令路径，shell 为 interpreter
	Script      string // shell 脚本正文，已在加载时渲染 .vars
	ArgTmpls    []*template.Template
	Timeout     time.Duration
	Cwd         string
	Lock        string
	Env         map[string]string
	Output      OutputConf
}

// Locks 返回所有工具用到的锁名
func (r *Resolved) Locks() []string {
	seen := map[string]bool{}
	var locks []string
	for _, t := range r.Tools {
		if t.Lock != "" && !seen[t.Lock] {
			seen[t.Lock] = true
			locks = append(locks, t.Lock)
		}
	}
	return locks
}

// HasErrors 报告是否存在 error 级别的问题
func (r *Resolved) HasErrors() bool {
	for _, i := range r.Issues {
		if i.Level == LevelError {
			return true
		}
	}
	return false
}

// ================= 校验问题 =================

type Level string

const (
	LevelError   Level = "error"
	LevelWarning Level = "warning"
)

type Issue struct {
	Level Level
	Code  string
	Where string
	Msg   string
}

func (i Issue) String() string {
	return fmt.Sprintf("%s [%s] %s: %s", i.Level, i.Code, i.Where, i.Msg)
}
