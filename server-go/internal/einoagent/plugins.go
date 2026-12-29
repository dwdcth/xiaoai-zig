package einoagent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"

	"yinxiang/server-go/internal/agent"
	"yinxiang/server-go/internal/gateway"
	"yinxiang/server-go/internal/memory"
)

// SilentOKToken signals ChatSkill that playback succeeded directly and no TTS reply should be spoken.
const SilentOKToken = "[SILENT_OK]"

// MusicController defines the typed playback operations used by MusicPlugin.
type MusicController interface {
	PlaySong(query, artist string) (started bool, msg string)
	PlayArtist(artist string) (started bool, msg string)
	PlayStory(series string, episode int, continueLast bool) (started bool, msg string)
	Control(action string, volume *int) (silentOK bool, msg string)
	PlaybackStatusSummary() string
	LiveState(recentPauseWindow time.Duration) string
	WasPausedWithin(window time.Duration) bool
	ResumeIfPaused() bool
}

// WeatherReport mirrors skill.WeatherReport without creating an import cycle.
type WeatherReport struct {
	City        string
	DayLabel    string
	Condition   string
	TempMinC    float64
	TempMaxC    float64
	CurrentTemp *float64
}

// FormatSpeech renders a concise spoken Chinese forecast.
func (r WeatherReport) FormatSpeech() string {
	if r.CurrentTemp != nil && r.DayLabel == "今天" {
		return fmt.Sprintf("%s%s%s，当前%.0f度，气温%.0f到%.0f度。",
			r.City, r.DayLabel, r.Condition, *r.CurrentTemp, r.TempMinC, r.TempMaxC)
	}
	return fmt.Sprintf("%s%s%s，气温%.0f到%.0f度。",
		r.City, r.DayLabel, r.Condition, r.TempMinC, r.TempMaxC)
}

// WeatherFetcher resolves weather forecasts for WeatherPlugin.
type WeatherFetcher interface {
	Fetch(ctx context.Context, city string, dayOffset int) (WeatherReport, error)
}

func rawStringOutput(_ context.Context, out any) (string, error) {
	if s, ok := out.(string); ok {
		return s, nil
	}
	return fmt.Sprint(out), nil
}

type speakerCtxKey struct{}

func withSpeakerID(ctx context.Context, speakerID string) context.Context {
	return context.WithValue(ctx, speakerCtxKey{}, memory.NormalizeSpeakerID(speakerID))
}

func speakerIDFromCtx(ctx context.Context) string {
	if v, ok := ctx.Value(speakerCtxKey{}).(string); ok && v != "" {
		return v
	}
	return "default"
}

// --- 1. MusicPlugin ---

var musicMutationToolNames = []string{
	"music_play_song",
	"music_play_artist",
	"music_play_story",
	"music_control",
}

// MusicPlugin provides typed music/story tools, 0ms LiveState injection, direct-return execution,
// and OnTurnEnd auto-resume for playback temporarily paused by a wake word.
type MusicPlugin struct {
	ctrl  MusicController
	cfgFn func() *gateway.Config
	tools []tool.BaseTool
}

// SetConfigGetter supplies dynamic config lookups (e.g. music_resume_window_sec).
func (p *MusicPlugin) SetConfigGetter(fn func() *gateway.Config) {
	p.cfgFn = fn
}

func (p *MusicPlugin) resumeWindow() time.Duration {
	if p.cfgFn != nil {
		if cfg := p.cfgFn(); cfg != nil {
			sec := cfg.Agent.EffectiveMusicResumeWindowSec()
			return time.Duration(sec) * time.Second
		}
	}
	return 45 * time.Second
}

// NewMusicPlugin constructs MusicPlugin bound to ctrl.
func NewMusicPlugin(ctrl MusicController) (*MusicPlugin, error) {
	p := &MusicPlugin{ctrl: ctrl}
	type playSongArgs struct {
		Query  string `json:"query" jsonschema:"required" jsonschema_description:"歌名或关键词"`
		Artist string `json:"artist,omitempty" jsonschema_description:"可选歌手名"`
	}
	tSong, err := utils.InferTool(
		"music_play_song",
		"按歌名或关键词点播单曲（支持本地曲库与在线搜歌）。用户明确要点歌时调用，不要用于询问当前在放什么歌。",
		func(_ context.Context, args playSongArgs) (string, error) {
			if p.ctrl == nil {
				return "音乐模块不可用", nil
			}
			started, msg := p.ctrl.PlaySong(args.Query, args.Artist)
			if started {
				return SilentOKToken, nil
			}
			if msg == "" {
				msg = "没有找到你想听的歌"
			}
			return msg, nil
		},
		utils.WithMarshalOutput(rawStringOutput),
	)
	if err != nil {
		return nil, err
	}

	type playArtistArgs struct {
		Artist string `json:"artist" jsonschema:"required" jsonschema_description:"歌手名，如凤凰传奇、周杰伦"`
	}
	tArtist, err := utils.InferTool(
		"music_play_artist",
		"播放指定歌手的多首歌曲（如“播放凤凰传奇的歌”）。",
		func(_ context.Context, args playArtistArgs) (string, error) {
			if p.ctrl == nil {
				return "音乐模块不可用", nil
			}
			started, msg := p.ctrl.PlayArtist(args.Artist)
			if started {
				return SilentOKToken, nil
			}
			if msg == "" {
				msg = "没有找到这位歌手的歌"
			}
			return msg, nil
		},
		utils.WithMarshalOutput(rawStringOutput),
	)
	if err != nil {
		return nil, err
	}

	type playStoryArgs struct {
		Series       string `json:"series,omitempty" jsonschema_description:"故事或专辑名称，如神奇校车"`
		Episode      int    `json:"episode,omitempty" jsonschema_description:"集数（从1开始，可选）"`
		ContinueLast bool   `json:"continue_last,omitempty" jsonschema_description:"是否继续上次的故事"`
	}
	tStory, err := utils.InferTool(
		"music_play_story",
		"播放有声故事或专辑剧集（支持按集点播或续播上次的故事）。",
		func(_ context.Context, args playStoryArgs) (string, error) {
			if p.ctrl == nil {
				return "音乐模块不可用", nil
			}
			started, msg := p.ctrl.PlayStory(args.Series, args.Episode, args.ContinueLast)
			if started {
				return SilentOKToken, nil
			}
			if msg == "" {
				msg = "没有找到这个故事"
			}
			return msg, nil
		},
		utils.WithMarshalOutput(rawStringOutput),
	)
	if err != nil {
		return nil, err
	}

	type controlArgs struct {
		Action string `json:"action" jsonschema:"required,enum=pause,enum=resume,enum=stop,enum=next,enum=switch_variant,enum=prev,enum=volume_set,enum=volume_up,enum=volume_down,enum=mode_repeat_one,enum=mode_repeat_all,enum=mode_shuffle,enum=favorite,enum=unfavorite" jsonschema_description:"控制动作；switch_variant 用于换一首/换一个/换个版本/不是这首（从同名或同关键词搜索结果中切换到下一首候选）"`
		Volume *int   `json:"volume,omitempty" jsonschema_description:"action=volume_set 时的目标音量（0到100）"`
	}
	tCtrl, err := utils.InferTool(
		"music_control",
		"控制播放器：暂停、继续、停止、上下首、换一首/换个版本(switch_variant)、音量数值调整、播放模式切换、收藏/取消收藏。",
		func(_ context.Context, args controlArgs) (string, error) {
			if p.ctrl == nil {
				return "音乐模块不可用", nil
			}
			silentOK, msg := p.ctrl.Control(args.Action, args.Volume)
			if silentOK {
				return SilentOKToken, nil
			}
			if msg == "" {
				msg = "已执行"
			}
			return msg, nil
		},
		utils.WithMarshalOutput(rawStringOutput),
	)
	if err != nil {
		return nil, err
	}

	type nowPlayingArgs struct{}
	tNow, err := utils.InferTool(
		"music_now_playing",
		"只读查询当前正在播放或刚播放的曲目、歌手、进度与队列摘要。",
		func(_ context.Context, _ nowPlayingArgs) (string, error) {
			if p.ctrl == nil {
				return "status=disabled 音乐模块不可用", nil
			}
			return p.ctrl.PlaybackStatusSummary(), nil
		},
		utils.WithMarshalOutput(rawStringOutput),
	)
	if err != nil {
		return nil, err
	}

	p.tools = []tool.BaseTool{tSong, tArtist, tStory, tCtrl, tNow}
	return p, nil
}

func (p *MusicPlugin) Name() string   { return "music" }
func (p *MusicPlugin) Tags() []string { return []string{"音乐", "歌", "播放", "放一首", "暂停", "继续", "下一首", "上一首", "换一首", "换一个", "换个版本", "不是这首", "音量", "声音", "故事", "第", "集", "收藏", "循环", "随机"} }
func (p *MusicPlugin) Enabled(cfg *gateway.Config) bool {
	return p.ctrl != nil && cfg != nil && cfg.Agent.Enabled && cfg.Agent.EnableMusicTool && cfg.Music.Enabled
}
func (p *MusicPlugin) Tools() []tool.BaseTool     { return p.tools }
func (p *MusicPlugin) DirectReturnTools() []string { return musicMutationToolNames }
func (p *MusicPlugin) PromptGuide() string {
	return "若上方[实时音箱播放状态]已给出曲目与歌手，用户问“播放的什么歌/谁唱的/放的啥”时直接口语回答，不要再调用搜索或播歌工具；用户说“换一首/换一个/换个版本/不是这首”时调用 music_control(action=\"switch_variant\")；点播或控制时直接调用对应 music_* 工具且不要说客套前缀。"
}
func (p *MusicPlugin) LiveState(_ context.Context, _ string) string {
	if p.ctrl == nil {
		return ""
	}
	win := p.resumeWindow()
	if win <= 0 {
		win = 45 * time.Second
	}
	return p.ctrl.LiveState(win)
}
func (p *MusicPlugin) OnTurnEnd(_ context.Context, outcome TurnOutcome) bool {
	if p.ctrl == nil || outcome.Interrupted || outcome.FallbackTriggered {
		return false
	}
	if trimmed := strings.TrimSpace(outcome.AssistantReply); strings.HasSuffix(trimmed, "？") || strings.HasSuffix(trimmed, "?") {
		return false
	}
	for _, name := range musicMutationToolNames {
		if outcome.ToolsCalled[name] {
			return false
		}
	}
	win := p.resumeWindow()
	if win > 0 && p.ctrl.WasPausedWithin(win) {
		if p.ctrl.ResumeIfPaused() {
			log.Printf("▶️ [eino/music] auto-resumed wake-paused playback after turn end")
			return true
		}
	}
	return false
}

// --- 2. WeatherPlugin ---

// WeatherPlugin wraps Open-Meteo weather queries as an Eino SkillPlugin.
type WeatherPlugin struct {
	fetcher     WeatherFetcher
	defaultCity string
	tools       []tool.BaseTool
}

// NewWeatherPlugin constructs WeatherPlugin backed by fetcher.
func NewWeatherPlugin(fetcher WeatherFetcher, defaultCity string) (*WeatherPlugin, error) {
	if strings.TrimSpace(defaultCity) == "" {
		defaultCity = "北京"
	}
	p := &WeatherPlugin{fetcher: fetcher, defaultCity: defaultCity}
	type weatherArgs struct {
		City      string `json:"city,omitempty" jsonschema_description:"城市名称，留空使用默认城市"`
		DayOffset int    `json:"day_offset,omitempty" jsonschema_description:"0=今天, 1=明天, 2=后天"`
	}
	t, err := utils.InferTool(
		"weather_query",
		fmt.Sprintf("查询指定城市今天、明天或后天的天气预报。用户未指定城市时 city 留空（默认城市：%s）。", p.defaultCity),
		func(ctx context.Context, args weatherArgs) (string, error) {
			if p.fetcher == nil {
				return "", fmt.Errorf("天气服务不可用")
			}
			city := strings.TrimSpace(args.City)
			if city == "" {
				city = p.defaultCity
			}
			offset := args.DayOffset
			if offset < 0 {
				offset = 0
			}
			if offset > 2 {
				offset = 2
			}
			rep, err := p.fetcher.Fetch(ctx, city, offset)
			if err != nil {
				return "", err
			}
			return rep.FormatSpeech(), nil
		},
		utils.WithMarshalOutput(rawStringOutput),
	)
	if err != nil {
		return nil, err
	}
	p.tools = []tool.BaseTool{t}
	return p, nil
}

func (p *WeatherPlugin) Name() string                      { return "weather" }
func (p *WeatherPlugin) Tags() []string                    { return []string{"天气", "下雨", "温度", "气温", "冷", "热", "带伞", "刮风", "预报"} }
func (p *WeatherPlugin) Enabled(cfg *gateway.Config) bool  { return p.fetcher != nil && cfg != nil && cfg.Agent.Enabled && cfg.Agent.ShouldEnableWeatherTool() && cfg.Weather.Enabled }
func (p *WeatherPlugin) Tools() []tool.BaseTool            { return p.tools }
func (p *WeatherPlugin) DirectReturnTools() []string       { return nil }
func (p *WeatherPlugin) LiveState(context.Context, string) string { return "" }
func (p *WeatherPlugin) PromptGuide() string               { return "" }
func (p *WeatherPlugin) OnTurnEnd(context.Context, TurnOutcome) bool { return false }

// --- 3. ReminderPlugin ---

// ReminderPlugin manages persisted SQLite timed reminders.
type ReminderPlugin struct {
	store   *memory.Store
	nowFunc func() time.Time
	tools   []tool.BaseTool
}

// NewReminderPlugin constructs ReminderPlugin backed by store.
func NewReminderPlugin(store *memory.Store) (*ReminderPlugin, error) {
	p := &ReminderPlugin{store: store, nowFunc: time.Now}
	type remArgs struct {
		Action       string `json:"action" jsonschema:"required,enum=set,enum=list,enum=cancel" jsonschema_description:"操作类型"`
		Content      string `json:"content,omitempty" jsonschema_description:"提醒内容，如喝水、关火"`
		DelaySeconds int    `json:"delay_seconds,omitempty" jsonschema_description:"相对延迟秒数，如5分钟填300"`
		TimeText     string `json:"time_text,omitempty" jsonschema_description:"RFC3339 或 YYYY-MM-DD HH:MM:SS 绝对时间（可选）"`
		ID           int64  `json:"id,omitempty" jsonschema_description:"取消提醒的编号ID（可选）"`
	}
	t, err := utils.InferTool(
		"reminder_manage",
		"设置、查看或取消持久化定时提醒与倒计时（到点自动语音播报）。",
		func(ctx context.Context, args remArgs) (string, error) {
			if p.store == nil {
				return "", fmt.Errorf("提醒存储未启用")
			}
			speaker := speakerIDFromCtx(ctx)
			now := p.nowFunc()
			switch strings.ToLower(strings.TrimSpace(args.Action)) {
			case "set":
				content := strings.TrimSpace(args.Content)
				if content == "" {
					return "", fmt.Errorf("缺少提醒内容 content")
				}
				var fireAt time.Time
				if args.DelaySeconds > 0 {
					fireAt = now.Add(time.Duration(args.DelaySeconds) * time.Second)
				} else if tt := strings.TrimSpace(args.TimeText); tt != "" {
					parsed, err := parseReminderISO(tt, now)
					if err != nil {
						return "", err
					}
					fireAt = parsed
				} else {
					return "", fmt.Errorf("需要提供 delay_seconds 或 time_text")
				}
				rem, err := p.store.CreateReminder(ctx, memory.Reminder{
					SpeakerID: speaker,
					Content:   content,
					FireAt:    fireAt,
				})
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("已设置提醒（编号%d）：%s，时间 %s", rem.ID, rem.Content, rem.FireAt.Format("15:04:05")), nil
			case "list":
				items, err := p.store.ListReminders(ctx, speaker, 10)
				if err != nil {
					return "", err
				}
				if len(items) == 0 {
					return "当前没有待触发的提醒。", nil
				}
				var b strings.Builder
				for _, r := range items {
					b.WriteString(fmt.Sprintf("- 编号%d %s（%s）\n", r.ID, r.Content, r.FireAt.Format("01-02 15:04:05")))
				}
				return strings.TrimSpace(b.String()), nil
			case "cancel":
				n, err := p.store.CancelReminder(ctx, speaker, args.ID, args.Content)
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
		},
		utils.WithMarshalOutput(rawStringOutput),
	)
	if err != nil {
		return nil, err
	}
	p.tools = []tool.BaseTool{t}
	return p, nil
}

func parseReminderISO(raw string, now time.Time) (time.Time, error) {
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts, nil
	}
	loc := now.Location()
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if ts, err := time.ParseInLocation(layout, raw, loc); err == nil {
			return ts, nil
		}
	}
	return time.Time{}, fmt.Errorf("无法解析时间 %q", raw)
}

func (p *ReminderPlugin) Name() string                      { return "reminder" }
func (p *ReminderPlugin) Tags() []string                    { return []string{"提醒", "闹钟", "倒计时", "分钟后", "小时后", "秒后", "叫我"} }
func (p *ReminderPlugin) Enabled(cfg *gateway.Config) bool  { return p.store != nil && cfg != nil && cfg.Agent.Enabled && cfg.Agent.EnableReminderTool }
func (p *ReminderPlugin) Tools() []tool.BaseTool            { return p.tools }
func (p *ReminderPlugin) DirectReturnTools() []string       { return nil }
func (p *ReminderPlugin) LiveState(context.Context, string) string { return "" }
func (p *ReminderPlugin) PromptGuide() string               { return "" }
func (p *ReminderPlugin) OnTurnEnd(context.Context, TurnOutcome) bool { return false }

// --- 4. MemoryIdentityPlugin ---

// MemoryIdentityPlugin exposes SQLite long-term memory tools plus users/<speaker>.md profile notes.
type MemoryIdentityPlugin struct {
	store *memory.Store
	soul  *SoulStore
	tools []tool.BaseTool
}

// NewMemoryIdentityPlugin constructs MemoryIdentityPlugin.
func NewMemoryIdentityPlugin(store *memory.Store, soul *SoulStore) (*MemoryIdentityPlugin, error) {
	p := &MemoryIdentityPlugin{store: store, soul: soul}
	type rememberArgs struct {
		Key   string `json:"key" jsonschema:"required" jsonschema_description:"简短键名，如 favorite_food"`
		Value string `json:"value" jsonschema:"required" jsonschema_description:"事实内容"`
	}
	tRemember, err := utils.InferTool(
		"memory_remember",
		"记住当前说话人的长期偏好、习惯或家庭事实。",
		func(ctx context.Context, args rememberArgs) (string, error) {
			if p.store == nil {
				return "", fmt.Errorf("记忆库未启用")
			}
			k, v := strings.TrimSpace(args.Key), strings.TrimSpace(args.Value)
			if k == "" || v == "" {
				return "", fmt.Errorf("key 和 value 不能为空")
			}
			sp := speakerIDFromCtx(ctx)
			if _, err := p.store.UpsertFact(ctx, memory.Fact{SpeakerID: sp, Key: k, Value: v, Source: "eino"}); err != nil {
				return "", err
			}
			return fmt.Sprintf("已记住：%s = %s", k, v), nil
		},
		utils.WithMarshalOutput(rawStringOutput),
	)
	if err != nil {
		return nil, err
	}

	type searchArgs struct {
		Query string `json:"query" jsonschema:"required" jsonschema_description:"检索关键词"`
	}
	tSearch, err := utils.InferTool(
		"memory_search",
		"检索当前说话人的长期记忆与历史对话（回答“我喜欢什么/我上次说过什么”）。",
		func(ctx context.Context, args searchArgs) (string, error) {
			if p.store == nil {
				return "", fmt.Errorf("记忆库未启用")
			}
			q := strings.TrimSpace(args.Query)
			if q == "" {
				return "", fmt.Errorf("query 不能为空")
			}
			sp := speakerIDFromCtx(ctx)
			var b strings.Builder
			if facts, _ := p.store.SearchFacts(ctx, sp, q, 6); len(facts) > 0 {
				b.WriteString("【相关事实】\n")
				for _, f := range facts {
					b.WriteString("- " + f.Key + ": " + f.Value + "\n")
				}
			}
			if msgs, _ := p.store.SearchMessages(ctx, sp, q, 6); len(msgs) > 0 {
				b.WriteString("【相关对话】\n")
				for _, m := range msgs {
					b.WriteString("- [" + m.Role + "] " + m.Content + "\n")
				}
			}
			if b.Len() == 0 {
				return "未找到与「" + q + "」相关的记忆。", nil
			}
			return strings.TrimSpace(b.String()), nil
		},
		utils.WithMarshalOutput(rawStringOutput),
	)
	if err != nil {
		return nil, err
	}

	type profileArgs struct {
		Note string `json:"note" jsonschema:"required" jsonschema_description:"一句简短的个人画像或听歌偏好笔记"`
	}
	tProfile, err := utils.InferTool(
		"user_profile_note",
		"向当前说话人的明文画像笔记（users/<speaker>.md）安全追加一条偏好或背景备注。",
		func(ctx context.Context, args profileArgs) (string, error) {
			if p.soul == nil {
				return "", fmt.Errorf("画像存储未启用")
			}
			sp := speakerIDFromCtx(ctx)
			if err := p.soul.AppendUserProfileNote(sp, args.Note); err != nil {
				return "", err
			}
			return "已更新用户画像笔记。", nil
		},
		utils.WithMarshalOutput(rawStringOutput),
	)
	if err != nil {
		return nil, err
	}

	p.tools = []tool.BaseTool{tRemember, tSearch, tProfile}
	return p, nil
}

func (p *MemoryIdentityPlugin) Name() string                      { return "memory" }
func (p *MemoryIdentityPlugin) Tags() []string                    { return []string{"记住", "记得", "喜欢", "偏好", "习惯", "我叫", "上次", "生日"} }
func (p *MemoryIdentityPlugin) Enabled(cfg *gateway.Config) bool  { return cfg != nil && cfg.Agent.Enabled && (cfg.Agent.EnableMemoryTool && p.store != nil || p.soul != nil) }
func (p *MemoryIdentityPlugin) Tools() []tool.BaseTool            { return p.tools }
func (p *MemoryIdentityPlugin) DirectReturnTools() []string       { return nil }
func (p *MemoryIdentityPlugin) LiveState(context.Context, string) string { return "" }
func (p *MemoryIdentityPlugin) PromptGuide() string               { return "" }
func (p *MemoryIdentityPlugin) OnTurnEnd(context.Context, TurnOutcome) bool { return false }

// --- 5. WebPlugin ---

// WebPlugin adapts agent's existing web_search and lookup_encyclopedia tools into Eino SkillPlugin.
type WebPlugin struct {
	tools []tool.BaseTool
}

// NewWebPlugin constructs WebPlugin from agent.WebToolConfig.
func NewWebPlugin(wcfg agent.WebToolConfig) (*WebPlugin, error) {
	type queryArgs struct {
		Query string `json:"query" jsonschema:"required" jsonschema_description:"搜索或百科查询关键词"`
	}
	ws := agent.NewWebSearchTool(wcfg)
	wk := agent.NewEncyclopediaTool(wcfg)

	tSearch, err := utils.InferTool(
		"web_search",
		"联网搜索最新信息、新闻或百科摘要。",
		func(ctx context.Context, args queryArgs) (string, error) {
			raw, _ := json.Marshal(args)
			return ws.Execute(ctx, agent.ToolContext{SpeakerID: speakerIDFromCtx(ctx)}, raw)
		},
		utils.WithMarshalOutput(rawStringOutput),
	)
	if err != nil {
		return nil, err
	}
	tEnc, err := utils.InferTool(
		"encyclopedia",
		"查询中文维基百科或百度百科词条摘要，适合知识科普与概念原理。",
		func(ctx context.Context, args queryArgs) (string, error) {
			raw, _ := json.Marshal(args)
			return wk.Execute(ctx, agent.ToolContext{SpeakerID: speakerIDFromCtx(ctx)}, raw)
		},
		utils.WithMarshalOutput(rawStringOutput),
	)
	if err != nil {
		return nil, err
	}
	return &WebPlugin{tools: []tool.BaseTool{tSearch, tEnc}}, nil
}

func (p *WebPlugin) Name() string                      { return "web" }
func (p *WebPlugin) Tags() []string                    { return []string{"新闻", "搜索", "查一下", "百科", "是什么", "谁是", "最新", "价格", "比赛"} }
func (p *WebPlugin) Enabled(cfg *gateway.Config) bool  { return cfg != nil && cfg.Agent.Enabled && cfg.Agent.EnableWebTool }
func (p *WebPlugin) Tools() []tool.BaseTool            { return p.tools }
func (p *WebPlugin) DirectReturnTools() []string       { return nil }
func (p *WebPlugin) LiveState(context.Context, string) string { return "" }
func (p *WebPlugin) PromptGuide() string               { return "" }
func (p *WebPlugin) OnTurnEnd(context.Context, TurnOutcome) bool { return false }
