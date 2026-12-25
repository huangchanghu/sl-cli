package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"sl-cli/internal/mcp/spec"
)

const testTools = `
version: 1
server:
  instructions: test instructions
  auth: {token: secret}
  allowed_origins: ["https://trusted.example.com"]
  audit_log: audit.jsonl
toolsets:
  - name: t
    tools:
      - name: echo
        description: echo the given text back for testing
        annotations: {read_only: true}
        params:
          - {name: text, type: string, free_text: true, description: text to echo}
          - {name: secret, type: string, free_text: true, required: false, sensitive: true, description: secret value}
        run: {type: exec, command: printf, args: ["%s", "{{.params.text}}"]}
      - name: sleeper
        description: sleep for a long time for testing
        annotations: {}
        timeout: 60s
        run: {type: shell, script: 'sleep 30 & wait'}
      - name: locked
        description: append markers to a file while holding a lock
        annotations: {}
        lock: shared
        params:
          - {name: file, type: string, free_text: true, description: target file}
        run: {type: shell, script: 'printf S >> "$1"; sleep 0.3; printf E >> "$1"', args: ["{{.params.file}}"]}
    prompts:
      - name: explore
        title: Explore
        description: explore a table step by step for testing
        params:
          - {name: table, description: table name}
          - {name: engine, description: engine, enum: [mysql, tidb], default: mysql}
        template: "explore {{.params.table}} on {{.params.engine}} with echo"
`

type fixture struct {
	srv *Server
	dir string
}

func newFixture(t *testing.T, opts Options) *fixture {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "mcp_tools.yaml")
	if err := os.WriteFile(p, []byte(testTools), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := spec.Load(p, spec.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.HasErrors() {
		t.Fatalf("issues: %v", res.Issues)
	}
	srv, err := New(res, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	return &fixture{srv: srv, dir: dir}
}

// startHTTP 用 t.Cleanup 关闭服务：之后注册的客户端会话会先关闭，否则 Close 会等待 SSE 长连接而卡住
func startHTTP(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts
}

type authTransport struct{ token string }

func (a authTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+a.token)
	return http.DefaultTransport.RoundTrip(r)
}

func connect(t *testing.T, url string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v0"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   url + "/mcp",
		HTTPClient: &http.Client{Transport: authTransport{"secret"}},
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func TestAuthAndOrigin(t *testing.T) {
	f := newFixture(t, Options{})
	ts := startHTTP(t, f.srv.Handler())

	do := func(header map[string]string) int {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{}`))
		for k, v := range header {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := do(nil); c != http.StatusUnauthorized {
		t.Errorf("no token: %d", c)
	}
	if c := do(map[string]string{"Authorization": "Bearer wrong"}); c != http.StatusUnauthorized {
		t.Errorf("wrong token: %d", c)
	}
	if c := do(map[string]string{"Authorization": "Bearer secret", "Origin": "https://evil.example.com"}); c != http.StatusForbidden {
		t.Errorf("evil origin: %d", c)
	}
	for _, origin := range []string{"https://trusted.example.com", "http://localhost:3000"} {
		if c := do(map[string]string{"Authorization": "Bearer secret", "Origin": origin}); c == http.StatusForbidden || c == http.StatusUnauthorized {
			t.Errorf("origin %s rejected: %d", origin, c)
		}
	}

	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("healthz: %d", resp.StatusCode)
	}
}

func TestListAndCall(t *testing.T) {
	f := newFixture(t, Options{Version: "v-test"})
	ts := startHTTP(t, f.srv.Handler())
	cs := connect(t, ts.URL)
	ctx := context.Background()

	init := cs.InitializeResult()
	if init.Instructions != "test instructions" || init.ServerInfo.Version != "v-test" {
		t.Errorf("initialize = %+v", init)
	}

	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != 3 || list.Tools[0].Name != "echo" {
		t.Fatalf("tools = %v", list.Tools)
	}
	if a := list.Tools[0].Annotations; a == nil || !a.ReadOnlyHint {
		t.Errorf("annotations = %+v", a)
	}

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"text": "hello; $(id)", "secret": "s3cr3t"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || res.Content[0].(*mcp.TextContent).Text != "hello; $(id)" {
		t.Errorf("result = %+v", res)
	}

	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "invalid arguments") {
		t.Errorf("invalid call result = %+v", res.Content)
	}

	entries := readAudit(t, filepath.Join(f.dir, "audit.jsonl"))
	if len(entries) != 2 {
		t.Fatalf("audit entries = %d", len(entries))
	}
	e := entries[0]
	if e.Tool != "echo" || e.Status != "ok" || e.Client != "test-client" || e.Session == "" || e.Args["secret"] != "***" {
		t.Errorf("audit = %+v", e)
	}
	if entries[1].Status != "invalid" {
		t.Errorf("audit[1] = %+v", entries[1])
	}
}

func TestPrompts(t *testing.T) {
	f := newFixture(t, Options{})
	ts := startHTTP(t, f.srv.Handler())
	cs := connect(t, ts.URL)
	ctx := context.Background()

	caps := cs.InitializeResult().Capabilities
	if caps.Prompts == nil || caps.Completions == nil {
		t.Errorf("capabilities = %+v", caps)
	}

	list, err := cs.ListPrompts(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Prompts) != 1 {
		t.Fatalf("prompts = %v", list.Prompts)
	}
	p := list.Prompts[0]
	if p.Name != "explore" || p.Title != "Explore" || len(p.Arguments) != 2 || !p.Arguments[0].Required || p.Arguments[1].Required {
		t.Errorf("prompt = %+v, args = %+v %+v", p, p.Arguments[0], p.Arguments[1])
	}

	got, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "explore", Arguments: map[string]string{"table": "orders"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 1 || got.Messages[0].Role != "user" || got.Messages[0].Content.(*mcp.TextContent).Text != "explore orders on mysql with echo" {
		t.Errorf("get = %+v", got.Messages)
	}

	_, err = cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "explore", Arguments: map[string]string{"table": "orders", "engine": "oracle"}})
	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != jsonrpc.CodeInvalidParams || !strings.Contains(rpcErr.Message, "engine") {
		t.Errorf("invalid enum err = %v", err)
	}

	comp, err := cs.Complete(ctx, &mcp.CompleteParams{
		Ref:      &mcp.CompleteReference{Type: "ref/prompt", Name: "explore"},
		Argument: mcp.CompleteParamsArgument{Name: "engine", Value: "ti"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(comp.Completion.Values) != 1 || comp.Completion.Values[0] != "tidb" {
		t.Errorf("complete = %+v", comp.Completion)
	}

	if entries := readAudit(t, filepath.Join(f.dir, "audit.jsonl")); len(entries) != 0 {
		t.Errorf("prompts must not be audited: %+v", entries)
	}
}

// 同一把锁的调用串行执行
func TestLockSerializes(t *testing.T) {
	f := newFixture(t, Options{})
	ts := startHTTP(t, f.srv.Handler())
	cs := connect(t, ts.URL)
	target := filepath.Join(f.dir, "marks")

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "locked", Arguments: map[string]any{"file": target}})
			if err != nil || res.IsError {
				t.Errorf("call: %v %+v", err, res)
			}
		}()
	}
	wg.Wait()
	b, _ := os.ReadFile(target)
	if string(b) != "SESE" {
		t.Errorf("marks = %q, want SESE", b)
	}
}

// 客户端取消调用后工具进程被终止
func TestClientCancel(t *testing.T) {
	f := newFixture(t, Options{})
	ts := startHTTP(t, f.srv.Handler())
	cs := connect(t, ts.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "sleeper"})
	if err == nil {
		t.Fatal("expected error for canceled call")
	}
	waitAudit(t, filepath.Join(f.dir, "audit.jsonl"), "canceled")
}

// 退出时终止仍在执行的工具，Serve 在 grace 之后返回
func TestServeShutdown(t *testing.T) {
	f := newFixture(t, Options{ShutdownGrace: 200 * time.Millisecond})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- f.srv.Serve(ctx, ln) }()

	cs := connect(t, "http://"+ln.Addr().String())
	go func() { _, _ = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "sleeper"}) }()
	time.Sleep(300 * time.Millisecond)

	start := time.Now()
	stop()
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("Serve: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("shutdown took %s", d)
	}
	waitAudit(t, filepath.Join(f.dir, "audit.jsonl"), "canceled")
}

func readAudit(t *testing.T, path string) []auditEntry {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []auditEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e auditEntry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func waitAudit(t *testing.T, path, status string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil && strings.Contains(string(b), `"status":"`+status+`"`) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	b, _ := os.ReadFile(path)
	t.Errorf("audit has no %s entry: %s", status, b)
}
