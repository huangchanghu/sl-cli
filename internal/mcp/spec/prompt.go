package spec

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"text/template"
	"unicode/utf8"
)

// PromptDef 是编译后的 prompt；只渲染文本，不执行命令
type PromptDef struct {
	Name        string
	Title       string
	Description string
	Toolset     string
	Params      []PromptParam
	Messages    []PromptMsgDef
	vars        map[string]string
}

type PromptMsgDef struct {
	Role string // user | assistant
	Tmpl *template.Template
}

// RenderedMessage 是渲染后的一条消息
type RenderedMessage struct {
	Role string
	Text string
}

// ArgError 表示调用方传入的 prompt 参数不合法，对应 JSON-RPC -32602
type ArgError struct{ Msg string }

func (e *ArgError) Error() string { return e.Msg }

func (l *linker) linkPrompt(ts *Toolset, p *Prompt) *PromptDef {
	where := fmt.Sprintf("toolsets[%s].prompts[%s]", ts.Name, p.Name)
	errCount := len(l.res.Issues)

	if !nameRe.MatchString(p.Name) {
		l.errorf("E2", where, "invalid prompt name %q, want %s", p.Name, nameRe)
	}
	desc := strings.TrimSpace(p.Description)
	if desc == "" {
		l.errorf("E3", where, "description is required")
	} else if utf8.RuneCountInString(desc) < 20 {
		l.warnf("W1", where, "description is shorter than 20 characters")
	}

	declared := map[string]bool{}
	for _, pp := range p.Params {
		pw := where + ".params[" + pp.Name + "]"
		if !paramNameRe.MatchString(pp.Name) {
			l.errorf("E2", pw, "invalid param name %q, want %s", pp.Name, paramNameRe)
		}
		if declared[pp.Name] {
			l.errorf("E2", pw, "duplicate param name %q", pp.Name)
		}
		declared[pp.Name] = true
		if strings.TrimSpace(pp.Description) == "" {
			l.errorf("E3", pw, "description is required")
		}
		if pp.Default != nil && len(pp.Enum) > 0 && !slices.Contains(pp.Enum, *pp.Default) {
			l.errorf("E10", pw, "default %q is not in enum", *pp.Default)
		}
	}

	msgs := p.Messages
	switch {
	case p.Template != "" && len(p.Messages) > 0:
		l.errorf("E13", where, "use either template or messages, not both")
	case p.Template != "":
		msgs = []PromptMessage{{Role: "user", Text: p.Template}}
	case len(p.Messages) == 0:
		l.errorf("E13", where, "template or messages is required")
	}

	def := &PromptDef{
		Name:        p.Name,
		Title:       p.Title,
		Description: desc,
		Toolset:     ts.Name,
		Params:      p.Params,
		vars:        l.res.Vars,
	}
	for i, m := range msgs {
		mw := fmt.Sprintf("%s.messages[%d]", where, i)
		if p.Template != "" {
			mw = where + ".template"
		}
		role := m.Role
		if role == "" {
			role = "user"
		}
		if role != "user" && role != "assistant" {
			l.errorf("E13", mw, "role must be user or assistant, got %q", m.Role)
		}
		if strings.TrimSpace(m.Text) == "" {
			l.errorf("E13", mw, "text is empty")
			continue
		}
		tmpl, err := template.New(mw).Option("missingkey=error").Parse(m.Text)
		if err != nil {
			l.errorf("E6", mw, "template error: %v", err)
			continue
		}
		for _, r := range collectRefs(tmpl) {
			l.checkRef(r, declared, mw)
		}
		def.Messages = append(def.Messages, PromptMsgDef{Role: role, Tmpl: tmpl})
	}

	if hasNewErrors(l.res.Issues[errCount:]) {
		return nil
	}
	return def
}

// Render 校验参数并渲染消息；参数问题返回 *ArgError。空字符串视为未填写
func (p *PromptDef) Render(args map[string]string) ([]RenderedMessage, error) {
	known := make(map[string]bool, len(p.Params))
	for _, pp := range p.Params {
		known[pp.Name] = true
	}
	for k := range args {
		if !known[k] {
			return nil, &ArgError{Msg: fmt.Sprintf("unknown argument %q", k)}
		}
	}

	values := make(map[string]any, len(p.Params))
	for _, pp := range p.Params {
		v := args[pp.Name]
		if v == "" {
			if pp.IsRequired() {
				return nil, &ArgError{Msg: fmt.Sprintf("argument %s: required", pp.Name)}
			}
			if pp.Default != nil {
				v = *pp.Default
			}
		} else {
			if n := utf8.RuneCountInString(v); n > DefaultStringMaxLength {
				return nil, &ArgError{Msg: fmt.Sprintf("argument %s: length %d exceeds %d", pp.Name, n, DefaultStringMaxLength)}
			}
			if len(pp.Enum) > 0 && !slices.Contains(pp.Enum, v) {
				return nil, &ArgError{Msg: fmt.Sprintf("argument %s: %q is not one of %v", pp.Name, v, pp.Enum)}
			}
		}
		values[pp.Name] = v
	}

	data := map[string]any{"params": values, "vars": p.vars}
	out := make([]RenderedMessage, 0, len(p.Messages))
	for _, m := range p.Messages {
		var buf bytes.Buffer
		if err := m.Tmpl.Execute(&buf, data); err != nil {
			return nil, fmt.Errorf("render prompt %s: %w", p.Name, err)
		}
		out = append(out, RenderedMessage{Role: m.Role, Text: strings.TrimSpace(buf.String())})
	}
	return out, nil
}

// Complete 返回参数 arg 的 enum 中以 prefix 开头的取值
func (p *PromptDef) Complete(arg, prefix string) []string {
	var out []string
	for _, pp := range p.Params {
		if pp.Name != arg {
			continue
		}
		for _, e := range pp.Enum {
			if strings.HasPrefix(e, prefix) {
				out = append(out, e)
			}
		}
	}
	return out
}
