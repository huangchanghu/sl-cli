package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"sl-cli/internal/mcp/runner"
	"sl-cli/internal/mcp/server"
	"sl-cli/internal/mcp/spec"
)

var (
	mcpAddr     string
	mcpToolsets []string
	mcpLogLevel string
	mcpJSON     bool
	mcpArgsJSON string
)

var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "MCP 服务：把 tools 文件中声明的工具和 prompt 通过 Streamable HTTP 暴露给 Agent",
	Long: `MCP 服务：把 tools 文件中声明的工具和 prompt 通过 Streamable HTTP 暴露给 Agent。

tools 文件独立于 CLI 命令配置，默认为 ~/.config/sl-cli/mcp_tools.yaml，
可用 --config 指定。格式参见 mcp_tools.example.yaml。`,
}

var mcpServeCmd = &cobra.Command{
	Use:   "serve",
	Short: "启动 MCP 服务（默认监听 127.0.0.1:8765/mcp）",
	Args:  cobra.NoArgs,
	Run: func(c *cobra.Command, _ []string) {
		res := mustLoadTools(mcpAddr, mcpToolsets)
		logger := newMCPLogger(mcpLogLevel)
		srv, err := server.New(res, server.Options{Version: Version, Logger: logger})
		if err != nil {
			fatalf("start mcp server: %v", err)
		}
		ln, err := net.Listen("tcp", res.Server.Addr)
		if err != nil {
			fatalf("listen %s: %v", res.Server.Addr, err)
		}

		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		// 第一次信号开始优雅退出；恢复默认信号处理，再按一次 Ctrl-C 立即退出
		go func() { <-ctx.Done(); stop() }()

		auth := "bearer token"
		if res.Server.Token == "" {
			auth = "disabled (loopback only)"
		}
		fmt.Fprintf(os.Stderr, "sl-cli MCP server listening on http://%s%s\n  config: %s\n  tools:  %d (%s)\n",
			ln.Addr(), res.Server.Endpoint, res.Path, len(res.Tools), strings.Join(toolNames(res), ", "))
		if len(res.Prompts) > 0 {
			fmt.Fprintf(os.Stderr, "  prompts: %d (%s)\n", len(res.Prompts), strings.Join(promptNames(res), ", "))
		}
		fmt.Fprintf(os.Stderr, "  auth:   %s\n", auth)
		if res.Server.AuditLog != "" {
			fmt.Fprintf(os.Stderr, "  audit:  %s\n", res.Server.AuditLog)
		}

		if err := srv.Serve(ctx, ln); err != nil {
			fatalf("serve: %v", err)
		}
		fmt.Fprintln(os.Stderr, "sl-cli MCP server stopped")
	},
}

var mcpCheckCmd = &cobra.Command{
	Use:   "check",
	Short: "校验 tools 文件（有 error 时退出码为 1）",
	Args:  cobra.NoArgs,
	Run: func(c *cobra.Command, _ []string) {
		res := mustLoadTools(mcpAddr, mcpToolsets)
		warnings := 0
		for _, i := range res.Issues {
			if i.Level == spec.LevelWarning {
				warnings++
			}
		}
		fmt.Printf("✅ %s: %d tools, %d prompts, %d warnings\n", res.Path, len(res.Tools), len(res.Prompts), warnings)
	},
}

var mcpToolsCmd = &cobra.Command{
	Use:   "tools",
	Short: "列出将暴露的工具（--json 输出与 tools/list 一致的结构）",
	Args:  cobra.NoArgs,
	Run: func(c *cobra.Command, _ []string) {
		res := mustLoadTools(mcpAddr, mcpToolsets)
		if mcpJSON {
			tools := make([]any, 0, len(res.Tools))
			for _, t := range res.Tools {
				tools = append(tools, server.MCPTool(t))
			}
			printJSON(map[string]any{"tools": tools})
			return
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "NAME\tTOOLSET\tDESCRIPTION")
		for _, t := range res.Tools {
			first, _, _ := strings.Cut(t.Description, "\n")
			fmt.Fprintf(w, "%s\t%s\t%s\n", t.Name, t.Toolset, first)
		}
		_ = w.Flush()
	},
}

var mcpCallCmd = &cobra.Command{
	Use:               "call <tool> [key=value ...]",
	Short:             "在本地直接调用一次工具，走与 serve 相同的执行流程（不经过锁、并发控制与审计）",
	Args:              cobra.MinimumNArgs(1),
	ValidArgsFunction: completeNames(toolNames),
	Run: func(c *cobra.Command, args []string) {
		res := mustLoadTools(mcpAddr, mcpToolsets)
		var tool *spec.ToolDef
		for _, t := range res.Tools {
			if t.Name == args[0] {
				tool = t
			}
		}
		if tool == nil {
			fatalf("tool %q not found (run 'sl-cli mcp tools' to list)", args[0])
		}

		raw := json.RawMessage(mcpArgsJSON)
		if mcpArgsJSON == "" {
			b, err := json.Marshal(parseKeyValues(tool, args[1:]))
			if err != nil {
				fatalf("encode arguments: %v", err)
			}
			raw = b
		} else if len(args) > 1 {
			fatalf("use either --args-json or key=value arguments, not both")
		}

		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		result := runner.New(res).Call(ctx, tool, raw).Result(tool)

		if mcpJSON {
			printJSON(server.ToCallToolResult(result))
		} else {
			for _, text := range result.Texts {
				if rest, ok := strings.CutPrefix(text, "[stderr]\n"); ok {
					fmt.Fprintln(os.Stderr, rest)
				} else {
					fmt.Println(text)
				}
			}
		}
		if result.IsError {
			os.Exit(1)
		}
	},
}

var mcpPromptsCmd = &cobra.Command{
	Use:   "prompts",
	Short: "列出将暴露的 prompt（--json 输出与 prompts/list 一致的结构）",
	Args:  cobra.NoArgs,
	Run: func(c *cobra.Command, _ []string) {
		res := mustLoadTools(mcpAddr, mcpToolsets)
		if mcpJSON {
			prompts := make([]any, 0, len(res.Prompts))
			for _, p := range res.Prompts {
				prompts = append(prompts, server.MCPPrompt(p))
			}
			printJSON(map[string]any{"prompts": prompts})
			return
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "NAME\tTOOLSET\tPARAMS\tDESCRIPTION")
		for _, p := range res.Prompts {
			params := make([]string, 0, len(p.Params))
			for _, pp := range p.Params {
				if pp.IsRequired() {
					params = append(params, pp.Name)
				} else {
					params = append(params, "["+pp.Name+"]")
				}
			}
			first, _, _ := strings.Cut(p.Description, "\n")
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", p.Name, p.Toolset, strings.Join(params, " "), first)
		}
		_ = w.Flush()
	},
}

var mcpPromptCmd = &cobra.Command{
	Use:               "prompt <name> [key=value ...]",
	Short:             "在本地渲染一次 prompt，输出消息文本（与 prompts/get 的结果一致）",
	Args:              cobra.MinimumNArgs(1),
	ValidArgsFunction: completeNames(promptNames),
	Run: func(c *cobra.Command, args []string) {
		res := mustLoadTools(mcpAddr, mcpToolsets)
		var prompt *spec.PromptDef
		for _, p := range res.Prompts {
			if p.Name == args[0] {
				prompt = p
			}
		}
		if prompt == nil {
			fatalf("prompt %q not found (run 'sl-cli mcp prompts' to list)", args[0])
		}
		kv := map[string]string{}
		for _, a := range args[1:] {
			k, v, ok := strings.Cut(a, "=")
			if !ok {
				fatalf("argument %q is not key=value", a)
			}
			kv[k] = v
		}
		msgs, err := prompt.Render(kv)
		if err != nil {
			fatalf("%v", err)
		}
		if mcpJSON {
			printJSON(server.ToGetPromptResult(prompt, msgs))
			return
		}
		for i, m := range msgs {
			if len(msgs) > 1 {
				if i > 0 {
					fmt.Println()
				}
				fmt.Printf("--- %s ---\n", m.Role)
			}
			fmt.Println(m.Text)
		}
	},
}

func init() {
	mcpCmd.PersistentFlags().StringSliceVar(&mcpToolsets, "toolsets", nil, "只启用这些 toolset（逗号分隔），优先于 enabled")
	mcpServeCmd.Flags().StringVar(&mcpAddr, "addr", "", "监听地址，覆盖 server.addr（默认 127.0.0.1:8765）")
	mcpServeCmd.Flags().StringVar(&mcpLogLevel, "log-level", "info", "日志级别：debug | info | warn | error")
	mcpCheckCmd.Flags().StringVar(&mcpAddr, "addr", "", "按该监听地址校验（与 serve 的 --addr 一致）")
	mcpToolsCmd.Flags().BoolVar(&mcpJSON, "json", false, "输出 JSON")
	mcpCallCmd.Flags().BoolVar(&mcpJSON, "json", false, "输出完整的 CallToolResult JSON")
	mcpCallCmd.Flags().StringVar(&mcpArgsJSON, "args-json", "", `以 JSON 对象传入全部参数，如 '{"sql":"SELECT 1"}'`)
	mcpPromptsCmd.Flags().BoolVar(&mcpJSON, "json", false, "输出 JSON")
	mcpPromptCmd.Flags().BoolVar(&mcpJSON, "json", false, "输出完整的 GetPromptResult JSON")

	mcpCmd.AddCommand(mcpServeCmd, mcpCheckCmd, mcpToolsCmd, mcpCallCmd, mcpPromptsCmd, mcpPromptCmd)
	rootCmd.AddCommand(mcpCmd)
}

// isMCPInvocation 去掉 sl-cli 自身的 --config 后，判断是否调用 mcp 子命令；
// 此时 --config 指 tools 文件，不能再按 CLI 配置加载
func isMCPInvocation(args []string) bool {
	args = stripConfigFlag(args)
	return len(args) > 0 && args[0] == "mcp"
}

// mustLoadTools 加载并校验 tools 文件，打印问题；有 error 时退出
func mustLoadTools(addr string, toolsets []string) *spec.Resolved {
	path := cfgFile
	if path == "" {
		path = spec.DefaultPath()
	}
	res, err := spec.Load(path, spec.Options{Addr: addr, Toolsets: toolsets})
	if err != nil {
		fatalf("%v", err)
	}
	for _, i := range res.Issues {
		fmt.Fprintln(os.Stderr, i)
	}
	if res.HasErrors() {
		fatalf("tools file has errors, see above")
	}
	return res
}

// parseKeyValues 把 key=value 按参数类型转换；转换失败时保留字符串，交给 schema 校验报错
func parseKeyValues(t *spec.ToolDef, kvs []string) map[string]any {
	types := map[string]string{}
	for _, p := range t.Params {
		types[p.Name] = p.Type
	}
	out := map[string]any{}
	for _, kv := range kvs {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			fatalf("argument %q is not key=value", kv)
		}
		switch types[k] {
		case "integer":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				out[k] = n
				continue
			}
		case "number":
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				out[k] = f
				continue
			}
		case "boolean":
			if b, err := strconv.ParseBool(v); err == nil {
				out[k] = b
				continue
			}
		}
		out[k] = v
	}
	return out
}

func toolNames(res *spec.Resolved) []string {
	names := make([]string, 0, len(res.Tools))
	for _, t := range res.Tools {
		names = append(names, t.Name)
	}
	return names
}

func promptNames(res *spec.Resolved) []string {
	names := make([]string, 0, len(res.Prompts))
	for _, p := range res.Prompts {
		names = append(names, p.Name)
	}
	return names
}

// completeNames 为第一个位置参数补全工具名或 prompt 名
func completeNames(names func(*spec.Resolved) []string) cobra.CompletionFunc {
	return func(c *cobra.Command, args []string, _ string) ([]cobra.Completion, cobra.ShellCompDirective) {
		if len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		path := cfgFile
		if path == "" {
			path = spec.DefaultPath()
		}
		res, err := spec.Load(path, spec.Options{Toolsets: mcpToolsets})
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return names(res), cobra.ShellCompDirectiveNoFileComp
	}
}

func newMCPLogger(level string) *slog.Logger {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		fatalf("invalid --log-level %q", level)
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: l}))
}

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		fatalf("encode json: %v", err)
	}
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "Error: "+format+"\n", args...)
	os.Exit(1)
}
