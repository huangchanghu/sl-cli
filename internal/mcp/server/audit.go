package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"sl-cli/internal/mcp/runner"
	"sl-cli/internal/mcp/spec"
)

// auditValueMaxRunes 是审计日志中单个参数值保留的最大字符数
const auditValueMaxRunes = 200

type auditLog struct {
	mu sync.Mutex
	f  *os.File
}

type auditEntry struct {
	TS          string         `json:"ts"`
	Session     string         `json:"session,omitempty"`
	Client      string         `json:"client,omitempty"`
	Tool        string         `json:"tool"`
	Args        map[string]any `json:"args,omitempty"`
	Status      string         `json:"status"`
	ExitCode    int            `json:"exit_code"`
	DurationMS  int64          `json:"duration_ms"`
	StdoutBytes int64          `json:"stdout_bytes"`
	Truncated   bool           `json:"truncated"`
}

// openAudit 打开审计日志（追加写，文件 0600、目录 0700）；path 为空表示关闭
func openAudit(path string) (*auditLog, error) {
	if path == "" {
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create audit log dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open audit log: %w", err)
	}
	return &auditLog{f: f}, nil
}

func (a *auditLog) record(e auditEntry) {
	if a == nil {
		return
	}
	line, err := json.Marshal(e)
	if err != nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.f != nil {
		_, _ = a.f.Write(append(line, '\n'))
	}
}

func (a *auditLog) close() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.f != nil {
		_ = a.f.Close()
		a.f = nil
	}
}

func newAuditEntry(req *mcp.CallToolRequest, t *spec.ToolDef, raw json.RawMessage, o *runner.Outcome, d time.Duration) auditEntry {
	e := auditEntry{
		TS:          time.Now().Format(time.RFC3339),
		Tool:        t.Name,
		Args:        auditArgs(t, raw, o.Args),
		Status:      string(o.Status),
		ExitCode:    o.ExitCode,
		DurationMS:  d.Milliseconds(),
		StdoutBytes: o.StdoutTotal,
		Truncated:   o.StdoutTotal > int64(len(o.Stdout)),
	}
	if req != nil && req.Session != nil {
		e.Session = req.Session.ID()
		if p := req.Session.InitializeParams(); p != nil && p.ClientInfo != nil {
			e.Client = p.ClientInfo.Name
		}
	}
	return e
}

// auditArgs 优先使用校验后的参数；校验失败时尽量解析原始参数。sensitive 参数打码，长值截断
func auditArgs(t *spec.ToolDef, raw json.RawMessage, validated map[string]any) map[string]any {
	args := validated
	if args == nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return map[string]any{"_raw": truncateRunes(string(raw))}
		}
	}
	if len(args) == 0 {
		return nil
	}
	sensitive := map[string]bool{}
	for _, p := range t.Params {
		if p.Sensitive {
			sensitive[p.Name] = true
		}
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		switch {
		case sensitive[k]:
			out[k] = "***"
		case isString(v):
			out[k] = truncateRunes(v.(string))
		default:
			out[k] = v
		}
	}
	return out
}

func isString(v any) bool {
	_, ok := v.(string)
	return ok
}

func truncateRunes(s string) string {
	if utf8.RuneCountInString(s) <= auditValueMaxRunes {
		return s
	}
	r := []rune(s)
	return fmt.Sprintf("%s…(%d chars)", string(r[:auditValueMaxRunes]), len(r))
}
