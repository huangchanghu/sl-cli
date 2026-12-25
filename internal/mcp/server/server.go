// Package server 把 tools 文件中的工具和 prompt 通过 MCP Streamable HTTP 暴露出去：
// 鉴权与 Origin 中间件、按锁名互斥与全局并发上限、审计日志、优雅退出。
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"sl-cli/internal/mcp/runner"
	"sl-cli/internal/mcp/spec"
)

const (
	sessionTimeout    = 30 * time.Minute
	readHeaderTimeout = 10 * time.Second
	// DefaultShutdownGrace 是收到退出信号后等待进行中调用结束的默认时间
	DefaultShutdownGrace = 10 * time.Second
)

type Options struct {
	Version       string
	Logger        *slog.Logger
	ShutdownGrace time.Duration // 0 表示 DefaultShutdownGrace
}

type Server struct {
	res     *spec.Resolved
	runner  *runner.Runner
	logger  *slog.Logger
	handler http.Handler
	global  chan struct{}
	locks   map[string]chan struct{}
	audit   *auditLog
	grace   time.Duration

	// 进行中调用计数；closing 置位后拒绝新调用，计数归零时关闭 drained
	mu        sync.Mutex
	closing   bool
	active    int
	drained   chan struct{}
	drainOnce sync.Once
	// root 在退出时取消，用于终止仍在执行的工具进程
	root       context.Context
	cancelRoot context.CancelFunc
}

// New 创建服务；调用方需保证 res 没有 error 级别的问题
func New(res *spec.Resolved, opts Options) (*Server, error) {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	audit, err := openAudit(res.Server.AuditLog)
	if err != nil {
		return nil, err
	}

	s := &Server{
		res:     res,
		runner:  runner.New(res),
		logger:  logger,
		global:  make(chan struct{}, res.Server.MaxConcurrency),
		locks:   map[string]chan struct{}{},
		audit:   audit,
		grace:   opts.ShutdownGrace,
		drained: make(chan struct{}),
	}
	if s.grace <= 0 {
		s.grace = DefaultShutdownGrace
	}
	s.root, s.cancelRoot = context.WithCancel(context.Background())
	for _, l := range res.Locks() {
		s.locks[l] = make(chan struct{}, 1)
	}

	ms := mcp.NewServer(&mcp.Implementation{Name: res.Server.Name, Version: opts.Version},
		&mcp.ServerOptions{
			Instructions:      res.Server.Instructions,
			Logger:            logger,
			CompletionHandler: completionHandler(res.Prompts),
		})
	for _, t := range res.Tools {
		ms.AddTool(MCPTool(t), s.toolHandler(t))
	}
	for _, p := range res.Prompts {
		ms.AddPrompt(MCPPrompt(p), promptHandler(p, logger))
	}
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return ms },
		&mcp.StreamableHTTPOptions{SessionTimeout: sessionTimeout, Logger: logger})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.Handle(res.Server.Endpoint, originGuard(res.Server.AllowedOrigins, bearerAuth(res.Server.Token, h)))
	s.handler = mux
	return s, nil
}

// Handler 返回完整的 HTTP 处理链（含 /healthz）
func (s *Server) Handler() http.Handler { return s.handler }

// Serve 在 ln 上提供服务，ctx 结束时优雅退出：
// 停止接收新请求，等待进行中的调用结束（最多 ShutdownGrace），之后终止剩余进程并关闭连接。
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	hs := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ErrorLog:          slog.NewLogLogger(s.logger.Handler(), slog.LevelWarn),
		// 不设置 WriteTimeout：SSE 响应流是长连接
	}
	errCh := make(chan error, 1)
	go func() { errCh <- hs.Serve(ln) }()

	select {
	case err := <-errCh:
		s.Close()
		return err
	case <-ctx.Done():
	}

	// 先关闭监听，再等待进行中的工具调用；SSE 长连接不参与等待，否则每次退出都要等满超时
	_ = ln.Close()
	s.mu.Lock()
	s.closing = true
	if s.active == 0 {
		s.drainOnce.Do(func() { close(s.drained) })
	}
	s.mu.Unlock()
	select {
	case <-s.drained:
	case <-time.After(s.grace):
		s.logger.Warn("shutdown grace period exceeded, terminating running tools")
		s.cancelRoot()
		<-s.drained // 进程按 KillGrace 终止，等待有上限
	}
	_ = hs.Close()
	s.Close()
	return nil
}

// Close 释放审计日志等资源
func (s *Server) Close() {
	s.cancelRoot()
	s.audit.close()
}

func (s *Server) toolHandler(t *spec.ToolDef) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if !s.begin() {
			return ToCallToolResult(runner.Result{IsError: true, Texts: []string{"server is shutting down"}}), nil
		}
		defer s.end()

		// 服务退出时也要终止进程，不依赖 SDK 传入的 ctx 是否派生自 HTTP 请求
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(s.root, cancel)
		defer stop()

		start := time.Now()
		var raw json.RawMessage
		if req.Params != nil {
			raw = req.Params.Arguments
		}

		var o *runner.Outcome
		release, err := s.acquire(ctx, t)
		if err != nil {
			status := runner.StatusBusy
			if ctx.Err() != nil {
				status = runner.StatusCanceled
			}
			o = &runner.Outcome{Status: status, Detail: err.Error(), ExitCode: -1}
		} else {
			o = s.runner.Call(ctx, t, raw)
			release()
		}
		elapsed := time.Since(start)

		s.logger.Info("tool call", "tool", t.Name, "status", o.Status, "exit_code", o.ExitCode,
			"duration", elapsed.Round(time.Millisecond))
		s.audit.record(newAuditEntry(req, t, raw, o, elapsed))
		return ToCallToolResult(o.Result(t)), nil
	}
}

func (s *Server) begin() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return false
	}
	s.active++
	return true
}

func (s *Server) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active--
	if s.closing && s.active == 0 {
		s.drainOnce.Do(func() { close(s.drained) })
	}
}

// acquire 先获取工具锁再获取全局并发槽（固定顺序避免死锁，也避免占着全局槽等锁）；
// 排队时间上限等于工具的 timeout
func (s *Server) acquire(ctx context.Context, t *spec.ToolDef) (func(), error) {
	wait, cancel := context.WithTimeout(ctx, t.Timeout)
	defer cancel()

	var lockCh chan struct{}
	if t.Lock != "" {
		lockCh = s.locks[t.Lock]
		select {
		case lockCh <- struct{}{}:
		case <-wait.Done():
			return nil, waitError(ctx, "lock "+t.Lock, t.Timeout)
		}
	}
	select {
	case s.global <- struct{}{}:
	case <-wait.Done():
		if lockCh != nil {
			<-lockCh
		}
		return nil, waitError(ctx, "a free slot (max_concurrency)", t.Timeout)
	}
	return func() {
		<-s.global
		if lockCh != nil {
			<-lockCh
		}
	}, nil
}

func waitError(ctx context.Context, what string, d time.Duration) error {
	if ctx.Err() != nil {
		return errors.New("canceled")
	}
	return fmt.Errorf("busy: waited %s for %s", d, what)
}

// MCPTool 把工具定义转换为 MCP 的 Tool 描述
func MCPTool(t *spec.ToolDef) *mcp.Tool {
	tool := &mcp.Tool{
		Name:        t.Name,
		Title:       t.Title,
		Description: t.Description,
		InputSchema: t.InputSchema,
	}
	if a := t.Annotations; a != nil {
		tool.Annotations = &mcp.ToolAnnotations{
			ReadOnlyHint:    a.ReadOnly != nil && *a.ReadOnly,
			DestructiveHint: a.Destructive,
			IdempotentHint:  a.Idempotent != nil && *a.Idempotent,
			OpenWorldHint:   a.OpenWorld,
		}
	}
	return tool
}

// ToCallToolResult 把 runner 的结果转换为 MCP 的 CallToolResult
func ToCallToolResult(r runner.Result) *mcp.CallToolResult {
	res := &mcp.CallToolResult{IsError: r.IsError}
	if r.Structured != nil {
		res.StructuredContent = r.Structured
	}
	for _, text := range r.Texts {
		res.Content = append(res.Content, &mcp.TextContent{Text: text})
	}
	return res
}
