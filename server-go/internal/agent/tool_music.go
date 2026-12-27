package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"yinxiang/server-go/internal/provider"
)

// MusicController abstracts in-process MusicSkill invocation without circular imports.
type MusicController interface {
	ExecuteText(text string) (handled bool, summary string)
}

type musicTool struct {
	ctrl MusicController
}

// NewMusicTool builds the music_control tool bound to the in-process MusicSkill.
func NewMusicTool(ctrl MusicController) Tool {
	return &musicTool{ctrl: ctrl}
}

func (t *musicTool) Slow() bool { return false }

func (t *musicTool) Definition() provider.ToolDefinition {
	return provider.ToolDefinition{
		Type: "function",
		Function: provider.ToolFunctionDef{
			Name:        "music_control",
			Description: "控制小爱音箱本地和在线音乐播放（搜索播放歌曲/歌手、暂停、继续、上一首、下一首、收藏）。当用户用自然语言点歌或控歌时调用。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{
						"type": "string",
						"enum": []string{"play_query", "pause", "resume", "next", "prev", "favorite", "status"},
					},
					"query": map[string]any{
						"type":        "string",
						"description": "play_query 时的歌名或歌手关键词",
					},
				},
				"required": []string{"action"},
			},
		},
	}
}

func (t *musicTool) Execute(_ context.Context, _ ToolContext, rawArgs json.RawMessage) (string, error) {
	if t.ctrl == nil {
		return "", fmt.Errorf("音乐模块不可用")
	}
	var args struct {
		Action string `json:"action"`
		Query  string `json:"query"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	var cmdText string
	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "play_query":
		q := strings.TrimSpace(args.Query)
		if q == "" {
			cmdText = "随便放首歌"
		} else {
			cmdText = "播放" + q
		}
	case "pause":
		cmdText = "暂停"
	case "resume":
		cmdText = "继续播放"
	case "next":
		cmdText = "下一首"
	case "prev":
		cmdText = "上一首"
	case "favorite":
		cmdText = "收藏这首歌"
	case "status":
		cmdText = "现在在放什么歌"
	default:
		return "", fmt.Errorf("不支持的音乐动作: %s", args.Action)
	}
	_, summary := t.ctrl.ExecuteText(cmdText)
	return summary, nil
}
