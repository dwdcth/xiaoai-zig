package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"yinxiang/server-go/internal/memory"
	"yinxiang/server-go/internal/provider"
)

type reminderTool struct {
	store   *memory.Store
	nowFunc func() time.Time
}

// NewReminderTool creates the manage_reminder tool persisted in SQLite.
func NewReminderTool(store *memory.Store) Tool {
	return &reminderTool{store: store, nowFunc: time.Now}
}

func (t *reminderTool) Slow() bool { return false }

func (t *reminderTool) Definition() provider.ToolDefinition {
	return provider.ToolDefinition{
		Type: "function",
		Function: provider.ToolFunctionDef{
			Name:        "manage_reminder",
			Description: "设置、查询或取消语音定时提醒/倒计时（持久化保存在本地数据库，到点会自动播报）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{
						"type": "string",
						"enum": []string{"set", "list", "cancel"},
					},
					"content": map[string]any{
						"type":        "string",
						"description": "提醒事项内容，如“喝水”“关火”",
					},
					"delay_seconds": map[string]any{
						"type":        "integer",
						"description": "相对当前时间的延迟秒数（如 5 分钟后填 300）",
					},
					"fire_at_iso": map[string]any{
						"type":        "string",
						"description": "RFC3339 或本地 ISO 绝对时间（可选）",
					},
					"repeat_rule": map[string]any{
						"type":        "string",
						"enum":        []string{"", "daily", "weekdays"},
						"description": "重复规则（可选）",
					},
					"id": map[string]any{
						"type":        "integer",
						"description": "取消指定提醒 ID（可选）",
					},
				},
				"required": []string{"action"},
			},
		},
	}
}

func (t *reminderTool) Execute(ctx context.Context, tc ToolContext, rawArgs json.RawMessage) (string, error) {
	if t.store == nil {
		return "", fmt.Errorf("提醒存储未启用")
	}
	var args struct {
		Action       string `json:"action"`
		Content      string `json:"content"`
		DelaySeconds int    `json:"delay_seconds"`
		FireAtISO    string `json:"fire_at_iso"`
		RepeatRule   string `json:"repeat_rule"`
		ID           int64  `json:"id"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	now := t.nowFunc()
	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "set":
		content := strings.TrimSpace(args.Content)
		if content == "" {
			return "", fmt.Errorf("缺少提醒内容 content")
		}
		var fireAt time.Time
		if args.DelaySeconds > 0 {
			fireAt = now.Add(time.Duration(args.DelaySeconds) * time.Second)
		} else if iso := strings.TrimSpace(args.FireAtISO); iso != "" {
			parsed, err := parseReminderTime(iso, now)
			if err != nil {
				return "", fmt.Errorf("时间格式无效: %w", err)
			}
			fireAt = parsed
		} else {
			return "", fmt.Errorf("需要提供 delay_seconds 或 fire_at_iso")
		}
		rem, err := t.store.CreateReminder(ctx, memory.Reminder{
			SpeakerID:  tc.SpeakerID,
			Content:    content,
			FireAt:     fireAt,
			RepeatRule: args.RepeatRule,
		})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("已设置提醒（编号 %d）：%s，触发时间 %s", rem.ID, rem.Content, rem.FireAt.Format("15:04:05")), nil

	case "list":
		items, err := t.store.ListReminders(ctx, tc.SpeakerID, 10)
		if err != nil {
			return "", err
		}
		if len(items) == 0 {
			return "当前没有待触发的提醒。", nil
		}
		var b strings.Builder
		b.WriteString("待触发提醒：\n")
		for _, r := range items {
			b.WriteString(fmt.Sprintf("- 编号%d %s（%s）\n", r.ID, r.Content, r.FireAt.Format("01-02 15:04:05")))
		}
		return strings.TrimSpace(b.String()), nil

	case "cancel":
		n, err := t.store.CancelReminder(ctx, tc.SpeakerID, args.ID, args.Content)
		if err != nil {
			return "", err
		}
		if n == 0 {
			return "没有找到匹配的待触发提醒。", nil
		}
		return fmt.Sprintf("已取消 %d 条提醒。", n), nil

	default:
		return "", fmt.Errorf("不支持的提醒动作: %s", args.Action)
	}
}

func parseReminderTime(iso string, now time.Time) (time.Time, error) {
	if ts, err := time.Parse(time.RFC3339, iso); err == nil {
		return ts, nil
	}
	loc := now.Location()
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if ts, err := time.ParseInLocation(layout, iso, loc); err == nil {
			return ts, nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse %q", iso)
}

var (
	relReminderRe    = regexp.MustCompile(`^([0-9零一二两三四五六七八九十百]+)\s*(秒钟?|分钟?|小时)后?(?:提醒我|叫我|闹钟)\s*(.+)$`)
	listReminderRe   = regexp.MustCompile(`^(?:查看|看看|有哪些|我的|列出).{0,4}提醒`)
	cancelReminderRe = regexp.MustCompile(`^(?:取消|删除|清除)(?:所有|全部)?(?:我的)?(.{0,12})提醒`)
)

// TryHandleFastPathReminder handles unambiguous Chinese countdown/list/cancel reminder utterances
// directly in SQLite so they work with 0ms LLM latency even when a model skips tool calling.
func TryHandleFastPathReminder(ctx context.Context, store *memory.Store, speakerID, text string, now time.Time) (reply string, handled bool) {
	if store == nil {
		return "", false
	}
	clean := strings.Trim(strings.TrimSpace(text), "。！？!?，, ")
	if clean == "" {
		return "", false
	}

	if m := relReminderRe.FindStringSubmatch(clean); len(m) == 4 {
		num, ok := parseChineseNumber(m[1])
		if !ok || num <= 0 {
			return "", false
		}
		unit := m[2]
		mult := 1
		switch {
		case strings.HasPrefix(unit, "分"):
			mult = 60
		case strings.HasPrefix(unit, "小时"):
			mult = 3600
		}
		delaySec := num * mult
		if delaySec > 7*24*3600 {
			return "", false
		}
		content := strings.TrimSpace(m[3])
		if content == "" {
			return "", false
		}
		if _, err := store.CreateReminder(ctx, memory.Reminder{
			SpeakerID: speakerID,
			Content:   content,
			FireAt:    now.Add(time.Duration(delaySec) * time.Second),
		}); err != nil {
			return "", false
		}
		return fmt.Sprintf("好的，%s%s后提醒你%s。", m[1], unit, content), true
	}

	if listReminderRe.MatchString(clean) {
		items, err := store.ListReminders(ctx, speakerID, 5)
		if err != nil {
			return "", false
		}
		if len(items) == 0 {
			return "你现在没有待触发的提醒。", true
		}
		var b strings.Builder
		b.WriteString("你现在有")
		b.WriteString(strconv.Itoa(len(items)))
		b.WriteString("个提醒：")
		for i, r := range items {
			if i > 0 {
				b.WriteString("，")
			}
			b.WriteString(r.FireAt.Format("15点04分"))
			b.WriteString(r.Content)
		}
		b.WriteString("。")
		return b.String(), true
	}

	if m := cancelReminderRe.FindStringSubmatch(clean); len(m) == 2 {
		match := strings.TrimSpace(strings.TrimSuffix(m[1], "的"))
		n, err := store.CancelReminder(ctx, speakerID, 0, match)
		if err != nil {
			return "", false
		}
		if n == 0 {
			return "没找到匹配的提醒。", true
		}
		return fmt.Sprintf("好的，已取消%d个提醒。", n), true
	}

	return "", false
}

func parseChineseNumber(s string) (int, bool) {
	if v, err := strconv.Atoi(s); err == nil {
		return v, true
	}
	digits := map[rune]int{
		'零': 0, '一': 1, '二': 2, '两': 2, '三': 3,
		'四': 4, '五': 5, '六': 6, '七': 7, '八': 8, '九': 9,
	}
	total := 0
	curr := 0
	for _, r := range s {
		switch r {
		case '十':
			if curr == 0 {
				curr = 1
			}
			total += curr * 10
			curr = 0
		case '百':
			if curr == 0 {
				curr = 1
			}
			total += curr * 100
			curr = 0
		default:
			d, ok := digits[r]
			if !ok {
				return 0, false
			}
			curr = d
		}
	}
	return total + curr, true
}
