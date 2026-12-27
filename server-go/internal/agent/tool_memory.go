package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"yinxiang/server-go/internal/memory"
	"yinxiang/server-go/internal/provider"
)

type rememberFactTool struct {
	store *memory.Store
}

// NewRememberFactTool creates remember_user_fact scoped to the active speaker_id.
func NewRememberFactTool(store *memory.Store) Tool {
	return &rememberFactTool{store: store}
}

func (t *rememberFactTool) Slow() bool { return false }

func (t *rememberFactTool) Definition() provider.ToolDefinition {
	return provider.ToolDefinition{
		Type: "function",
		Function: provider.ToolFunctionDef{
			Name:        "remember_user_fact",
			Description: "记录当前说话人的长期偏好、习惯或家庭事实（如饮食习惯、生日、称呼），无需用户显式说“记住”。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"key":   map[string]any{"type": "string", "description": "简短键名，如 coffee_habit, daughter_birthday"},
					"value": map[string]any{"type": "string", "description": "要记住的事实内容"},
				},
				"required": []string{"key", "value"},
			},
		},
	}
}

func (t *rememberFactTool) Execute(ctx context.Context, tc ToolContext, rawArgs json.RawMessage) (string, error) {
	if t.store == nil {
		return "", fmt.Errorf("记忆库未启用")
	}
	var args struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	key := strings.TrimSpace(args.Key)
	val := strings.TrimSpace(args.Value)
	if key == "" || val == "" {
		return "", fmt.Errorf("key 和 value 不能为空")
	}
	if _, err := t.store.UpsertFact(ctx, memory.Fact{
		SpeakerID: tc.SpeakerID,
		Key:       key,
		Value:     val,
		Source:    "agent",
	}); err != nil {
		return "", err
	}
	return fmt.Sprintf("已为 %s 记住：%s = %s", memory.NormalizeSpeakerID(tc.SpeakerID), key, val), nil
}

type searchMemoryTool struct {
	store *memory.Store
}

// NewSearchMemoryTool creates search_user_memory scoped to the active speaker_id.
func NewSearchMemoryTool(store *memory.Store) Tool {
	return &searchMemoryTool{store: store}
}

func (t *searchMemoryTool) Slow() bool { return false }

func (t *searchMemoryTool) Definition() provider.ToolDefinition {
	return provider.ToolDefinition{
		Type: "function",
		Function: provider.ToolFunctionDef{
			Name:        "search_user_memory",
			Description: "检索当前说话人的历史对话和长期记忆，用于回答“我上次说过什么”“我喜欢什么”之类的问题。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "description": "搜索关键词"},
				},
				"required": []string{"query"},
			},
		},
	}
}

func (t *searchMemoryTool) Execute(ctx context.Context, tc ToolContext, rawArgs json.RawMessage) (string, error) {
	if t.store == nil {
		return "", fmt.Errorf("记忆库未启用")
	}
	var args struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	q := strings.TrimSpace(args.Query)
	if q == "" {
		return "", fmt.Errorf("query 不能为空")
	}
	var b strings.Builder
	facts, _ := t.store.SearchFacts(ctx, tc.SpeakerID, q, 6)
	if len(facts) > 0 {
		b.WriteString("【相关事实】\n")
		for _, f := range facts {
			b.WriteString("- ")
			b.WriteString(f.Key)
			b.WriteString(": ")
			b.WriteString(f.Value)
			b.WriteByte('\n')
		}
	}
	msgs, _ := t.store.SearchMessages(ctx, tc.SpeakerID, q, 6)
	if len(msgs) > 0 {
		b.WriteString("【相关历史对话】\n")
		for _, m := range msgs {
			b.WriteString("- [")
			b.WriteString(m.Role)
			b.WriteString("] ")
			b.WriteString(m.Content)
			b.WriteByte('\n')
		}
	}
	if b.Len() == 0 {
		return "未找到与「" + q + "」相关的记忆。", nil
	}
	return strings.TrimSpace(b.String()), nil
}
