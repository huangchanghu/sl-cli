package spec

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

const validPrompts = `
version: 1
vars:
  team: ads
toolsets:
  - name: dbms
    prompts:
      - name: dbms_explore_table
        title: explore
        description: Explore a table step by step and summarize what it stores.
        params:
          - {name: table, description: table name}
          - {name: engine, description: engine, enum: [mysql, tidb], default: mysql}
          - {name: instance, description: instance, required: false}
        template: |
          table={{.params.table}} engine={{.params.engine}} team={{.vars.team}}
          {{if .params.instance}}instance={{.params.instance}}{{else}}no instance{{end}}
      - name: dbms_two_messages
        description: Two messages, the second one is an assistant example.
        messages:
          - {text: "question {{.params.q}}"}
          - {role: assistant, text: answer}
        params:
          - {name: q, description: question}
  - name: off
    enabled: false
    prompts:
      - name: off_prompt
        description: A prompt in a disabled toolset is not exposed.
        template: hidden
`

func TestPromptLoad(t *testing.T) {
	res := load(t, validPrompts, Options{})
	if res.HasErrors() {
		t.Fatalf("unexpected issues: %v", res.Issues)
	}
	var names []string
	for _, p := range res.Prompts {
		names = append(names, p.Name)
	}
	if !reflect.DeepEqual(names, []string{"dbms_explore_table", "dbms_two_messages"}) {
		t.Errorf("prompts = %v", names)
	}
	if len(res.Tools) != 0 {
		t.Errorf("tools = %d", len(res.Tools))
	}
}

func TestPromptRender(t *testing.T) {
	res := load(t, validPrompts, Options{})
	p := res.Prompts[0]

	msgs, err := p.Render(map[string]string{"table": "orders", "instance": ""})
	if err != nil {
		t.Fatal(err)
	}
	want := "table=orders engine=mysql team=ads\nno instance"
	if len(msgs) != 1 || msgs[0].Role != "user" || msgs[0].Text != want {
		t.Errorf("msgs = %+v", msgs)
	}

	msgs, err = p.Render(map[string]string{"table": "a {{.vars.team}} $(rm -rf ~)", "engine": "tidb", "instance": "db1"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msgs[0].Text, "table=a {{.vars.team}} $(rm -rf ~) engine=tidb") || !strings.Contains(msgs[0].Text, "instance=db1") {
		t.Errorf("argument values must be inserted verbatim: %q", msgs[0].Text)
	}

	two, err := res.Prompts[1].Render(map[string]string{"q": "why"})
	if err != nil {
		t.Fatal(err)
	}
	if len(two) != 2 || two[0].Text != "question why" || two[1].Role != "assistant" {
		t.Errorf("messages = %+v", two)
	}

	bad := []map[string]string{
		{},
		{"table": ""},
		{"table": "x", "engine": "oracle"},
		{"table": "x", "nope": "1"},
		{"table": strings.Repeat("长", DefaultStringMaxLength+1)},
	}
	for _, args := range bad {
		var ae *ArgError
		if _, err := p.Render(args); !errors.As(err, &ae) {
			t.Errorf("Render(%v) err = %v, want ArgError", args, err)
		}
	}

	if got := p.Complete("engine", "t"); !reflect.DeepEqual(got, []string{"tidb"}) {
		t.Errorf("Complete = %v", got)
	}
	if got := p.Complete("table", ""); got != nil {
		t.Errorf("Complete without enum = %v", got)
	}
}

func TestPromptRules(t *testing.T) {
	cases := []struct {
		name, body, code string
	}{
		{"E2 name", `{name: Bad-Name, description: a long enough description here, template: x}`, "E2"},
		{"E3 description", `{name: p1, template: x}`, "E3"},
		{"E3 param description", `{name: p1, description: a long enough description here, template: x, params: [{name: a}]}`, "E3"},
		{"E6 undeclared param", `{name: p1, description: a long enough description here, template: "{{.params.nope}}"}`, "E6"},
		{"E6 undefined var", `{name: p1, description: a long enough description here, template: "{{.vars.nope}}"}`, "E6"},
		{"E6 syntax", `{name: p1, description: a long enough description here, template: "{{.params.a"}`, "E6"},
		{"E10 default not in enum", `{name: p1, description: a long enough description here, template: x, params: [{name: a, description: x, enum: [m], default: n}]}`, "E10"},
		{"E13 both", `{name: p1, description: a long enough description here, template: x, messages: [{text: y}]}`, "E13"},
		{"E13 neither", `{name: p1, description: a long enough description here}`, "E13"},
		{"E13 role", `{name: p1, description: a long enough description here, messages: [{role: system, text: y}]}`, "E13"},
		{"E13 empty text", `{name: p1, description: a long enough description here, messages: [{text: "  "}]}`, "E13"},
		{"W1 short", `{name: p1, description: short, template: x}`, "W1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := load(t, "version: 1\ntoolsets:\n  - name: a\n    prompts:\n      - "+tc.body+"\n", Options{})
			if codes(res)[tc.code] == 0 {
				t.Errorf("expected %s, got %v", tc.code, res.Issues)
			}
		})
	}

	res := load(t, "version: 1\ntoolsets:\n  - name: a\n", Options{})
	if codes(res)["E13"] == 0 {
		t.Errorf("empty toolset: expected E13, got %v", res.Issues)
	}
	res = load(t, `version: 1
toolsets:
  - name: a
    prompts: [{name: p1, description: a long enough description here, template: x}]
  - name: b
    prompts: [{name: p1, description: a long enough description here, template: x}]
`, Options{})
	if codes(res)["E2"] == 0 {
		t.Errorf("duplicate prompt: expected E2, got %v", res.Issues)
	}
}

func TestPromptToolsetsFilter(t *testing.T) {
	res := load(t, validPrompts, Options{Toolsets: []string{"off"}})
	if res.HasErrors() || len(res.Prompts) != 1 || res.Prompts[0].Name != "off_prompt" {
		t.Errorf("prompts = %v, issues = %v", res.Prompts, res.Issues)
	}
}
