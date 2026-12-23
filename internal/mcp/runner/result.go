package runner

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"sl-cli/internal/mcp/spec"
)

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

// Result 是与 MCP SDK 无关的工具结果，由 server 转换为 CallToolResult
type Result struct {
	IsError    bool
	Texts      []string // 依次作为 TextContent
	Structured any      // output.format 为 json 时的 structuredContent，总是对象
}

// Result 按规范 6.6 节组装结果
func (o *Outcome) Result(t *spec.ToolDef) Result {
	stripANSI := t.Output.StripANSI
	stdout := clean(o.Stdout, o.StdoutTotal, stripANSI)
	stderr := clean(o.Stderr, o.StderrTotal, stripANSI)

	if o.Status == StatusOK {
		res := Result{Texts: []string{stdout}}
		if stdout == "" {
			res.Texts[0] = "(no output)"
		}
		if t.Output.Format == "json" {
			structured, err := parseStructured(o.Stdout, o.StdoutTotal)
			if err != nil {
				return Result{IsError: true, Texts: withOutputs("invalid JSON output: "+err.Error(), stderr, stdout)}
			}
			res.Structured = structured
		}
		if stderr != "" {
			res.Texts = append(res.Texts, "[stderr]\n"+stderr)
		}
		return res
	}

	head := o.Detail
	if head == "" {
		head = string(o.Status)
	}
	return Result{IsError: true, Texts: withOutputs(head, stderr, stdout)}
}

func withOutputs(head, stderr, stdout string) []string {
	texts := []string{head}
	if stderr != "" {
		texts = append(texts, "[stderr]\n"+stderr)
	}
	if stdout != "" {
		texts = append(texts, "[stdout]\n"+stdout)
	}
	return texts
}

// clean 去掉 ANSI 颜色码，修正截断处的 UTF-8 边界，并在截断时追加说明
func clean(b []byte, total int64, stripANSI bool) string {
	truncated := total > int64(len(b))
	if truncated {
		b = trimPartialRune(b)
	}
	s := string(b)
	if stripANSI {
		s = ansiRe.ReplaceAllString(s, "")
	}
	s = strings.TrimRight(s, "\n")
	if truncated {
		s += fmt.Sprintf("\n[truncated: %d bytes total]", total)
	}
	return s
}

// trimPartialRune 去掉末尾被截断的不完整 UTF-8 字符（最多 3 字节）
func trimPartialRune(b []byte) []byte {
	for i := 0; i < utf8.UTFMax-1 && len(b) > 0; i++ {
		if r, size := utf8.DecodeLastRune(b); r != utf8.RuneError || size > 1 {
			break
		}
		b = b[:len(b)-1]
	}
	return b
}

// parseStructured 解析 JSON 输出；MCP 要求 structuredContent 是对象，数组或标量包装为 {"result": 值}
func parseStructured(b []byte, total int64) (any, error) {
	if total > int64(len(b)) {
		return nil, fmt.Errorf("output truncated at %d bytes, raise output.max_bytes", len(b))
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	if obj, ok := v.(map[string]any); ok {
		return obj, nil
	}
	return map[string]any{"result": v}, nil
}
