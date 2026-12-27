package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"yinxiang/server-go/internal/provider"
)

const maxToolOutputRunes = 2400

// ToolContext carries per-turn speaker context into tool executions.
type ToolContext struct {
	SpeakerID  string
	SessionKey string
}

// Tool is a callable capability exposed to the in-process AgentProvider.
type Tool interface {
	Definition() provider.ToolDefinition
	// Slow reports whether invoking this tool warrants a 0ms spoken filler phrase (e.g. web/wiki lookups).
	Slow() bool
	Execute(ctx context.Context, tc ToolContext, rawArgs json.RawMessage) (string, error)
}

// Registry manages registered agent tools and runs single calls serially or multiple calls concurrently in order.
type Registry struct {
	mu    sync.RWMutex
	order []string
	tools map[string]Tool
}

// NewRegistry returns an empty tool registry.
func NewRegistry() *Registry {
	return &Registry{tools: make(map[string]Tool)}
}

// Register adds or replaces a tool in the registry.
func (r *Registry) Register(t Tool) {
	if t == nil {
		return
	}
	name := t.Definition().Function.Name
	if name == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.tools[name]; !exists {
		r.order = append(r.order, name)
	}
	r.tools[name] = t
}

// Definitions returns tool definitions in registration order.
func (r *Registry) Definitions() []provider.ToolDefinition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	defs := make([]provider.ToolDefinition, 0, len(r.order))
	for _, name := range r.order {
		if t, ok := r.tools[name]; ok {
			defs = append(defs, t.Definition())
		}
	}
	return defs
}

// HasSlow reports whether any requested tool call is marked Slow().
func (r *Registry) HasSlow(calls []provider.ToolCall) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, c := range calls {
		if t, ok := r.tools[c.Function.Name]; ok && t.Slow() {
			return true
		}
	}
	return false
}

// ExecuteAll executes calls (serially for 1 call, concurrently with order preservation for 2+).
func (r *Registry) ExecuteAll(ctx context.Context, tc ToolContext, calls []provider.ToolCall) []provider.ChatMessage {
	results := make([]provider.ChatMessage, len(calls))
	if len(calls) == 1 {
		results[0] = r.execOne(ctx, tc, calls[0])
		return results
	}
	var wg sync.WaitGroup
	for i, c := range calls {
		wg.Add(1)
		go func(idx int, call provider.ToolCall) {
			defer wg.Done()
			results[idx] = r.execOne(ctx, tc, call)
		}(i, c)
	}
	wg.Wait()
	return results
}

func (r *Registry) execOne(ctx context.Context, tc ToolContext, call provider.ToolCall) provider.ChatMessage {
	r.mu.RLock()
	tool, ok := r.tools[call.Function.Name]
	r.mu.RUnlock()
	var content string
	if !ok {
		content = fmt.Sprintf("错误：未知工具 %q", call.Function.Name)
	} else {
		rawArgs := json.RawMessage(call.Function.Arguments)
		if len(rawArgs) == 0 {
			rawArgs = json.RawMessage(`{}`)
		}
		out, err := tool.Execute(ctx, tc, rawArgs)
		if err != nil {
			content = fmt.Sprintf("工具执行失败：%v", err)
		} else {
			content = softTrimRunes(out, maxToolOutputRunes)
		}
	}
	return provider.ChatMessage{
		Role:       provider.RoleTool,
		ToolCallID: call.ID,
		Content:    content,
	}
}

func softTrimRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…（内容已截断）"
}
