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

// TerminalTool is optionally implemented by tools whose successful invocation completes
// the turn immediately without triggering a follow-up LLM step (e.g. music playback control).
type TerminalTool interface {
	IsTerminal(rawArgs json.RawMessage, err error) bool
}

// ExecuteAll executes calls (serially for 1 call, concurrently with order preservation for 2+).
func (r *Registry) ExecuteAll(ctx context.Context, tc ToolContext, calls []provider.ToolCall) []provider.ChatMessage {
	msgs, _ := r.ExecuteAllWithMeta(ctx, tc, calls)
	return msgs
}

// ExecuteAllWithMeta executes calls and reports whether all calls were terminal (no follow-up LLM step needed).
func (r *Registry) ExecuteAllWithMeta(ctx context.Context, tc ToolContext, calls []provider.ToolCall) ([]provider.ChatMessage, bool) {
	results := make([]provider.ChatMessage, len(calls))
	terms := make([]bool, len(calls))
	if len(calls) == 1 {
		results[0], terms[0] = r.execOneWithMeta(ctx, tc, calls[0])
		return results, terms[0]
	}
	var wg sync.WaitGroup
	for i, c := range calls {
		wg.Add(1)
		go func(idx int, call provider.ToolCall) {
			defer wg.Done()
			results[idx], terms[idx] = r.execOneWithMeta(ctx, tc, call)
		}(i, c)
	}
	wg.Wait()
	allTerm := len(terms) > 0
	for _, ok := range terms {
		if !ok {
			allTerm = false
			break
		}
	}
	return results, allTerm
}

func (r *Registry) execOneWithMeta(ctx context.Context, tc ToolContext, call provider.ToolCall) (provider.ChatMessage, bool) {
	r.mu.RLock()
	tool, ok := r.tools[call.Function.Name]
	r.mu.RUnlock()
	var content string
	var terminal bool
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
		if tt, hasTerm := tool.(TerminalTool); hasTerm {
			terminal = tt.IsTerminal(rawArgs, err)
		}
	}
	return provider.ChatMessage{
		Role:       provider.RoleTool,
		ToolCallID: call.ID,
		Content:    content,
	}, terminal
}

func softTrimRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…（内容已截断）"
}
