package server

import (
	"context"
	"errors"
	"log/slog"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"sl-cli/internal/mcp/spec"
)

// maxCompletionValues 是 MCP 规定的单次补全结果上限
const maxCompletionValues = 100

// promptHandler 只渲染文本，不执行命令，因此不经过锁、并发控制与审计
func promptHandler(p *spec.PromptDef, logger *slog.Logger) mcp.PromptHandler {
	return func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		msgs, err := p.Render(req.Params.Arguments)
		if err != nil {
			logger.Info("prompt get", "prompt", p.Name, "status", "invalid", "error", err)
			var ae *spec.ArgError
			if errors.As(err, &ae) {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: ae.Msg}
			}
			return nil, err
		}
		logger.Info("prompt get", "prompt", p.Name, "status", "ok")
		return ToGetPromptResult(p, msgs), nil
	}
}

// completionHandler 为 prompt 参数提供 enum 补全；返回 nil 表示没有参数声明 enum
func completionHandler(prompts []*spec.PromptDef) func(context.Context, *mcp.CompleteRequest) (*mcp.CompleteResult, error) {
	byName := map[string]*spec.PromptDef{}
	hasEnum := false
	for _, p := range prompts {
		byName[p.Name] = p
		for _, pp := range p.Params {
			hasEnum = hasEnum || len(pp.Enum) > 0
		}
	}
	if !hasEnum {
		return nil
	}
	return func(_ context.Context, req *mcp.CompleteRequest) (*mcp.CompleteResult, error) {
		res := &mcp.CompleteResult{}
		if req.Params.Ref.Type != "ref/prompt" {
			return res, nil
		}
		p := byName[req.Params.Ref.Name]
		if p == nil {
			return res, nil
		}
		values := p.Complete(req.Params.Argument.Name, req.Params.Argument.Value)
		res.Completion.Total = len(values)
		if len(values) > maxCompletionValues {
			values = values[:maxCompletionValues]
			res.Completion.HasMore = true
		}
		res.Completion.Values = values
		return res, nil
	}
}

// MCPPrompt 把 prompt 定义转换为 MCP 的 Prompt 描述
func MCPPrompt(p *spec.PromptDef) *mcp.Prompt {
	mp := &mcp.Prompt{Name: p.Name, Title: p.Title, Description: p.Description}
	for _, pp := range p.Params {
		mp.Arguments = append(mp.Arguments, &mcp.PromptArgument{
			Name:        pp.Name,
			Description: pp.Description,
			Required:    pp.IsRequired(),
		})
	}
	return mp
}

// ToGetPromptResult 把渲染结果转换为 MCP 的 GetPromptResult
func ToGetPromptResult(p *spec.PromptDef, msgs []spec.RenderedMessage) *mcp.GetPromptResult {
	res := &mcp.GetPromptResult{Description: p.Description}
	for _, m := range msgs {
		res.Messages = append(res.Messages, &mcp.PromptMessage{Role: mcp.Role(m.Role), Content: &mcp.TextContent{Text: m.Text}})
	}
	return res
}
