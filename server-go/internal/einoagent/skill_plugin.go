package einoagent

import (
	"context"
	"strings"

	"github.com/cloudwego/eino/components/tool"

	"yinxiang/server-go/internal/gateway"
)

// TurnOutcome summarizes the completed turn passed to every enabled SkillPlugin.OnTurnEnd hook.
type TurnOutcome struct {
	SpeakerID         string
	UserText          string
	AssistantReply    string
	FallbackTriggered bool
	ToolsCalled       map[string]bool
	Interrupted       bool
}

// SkillPlugin defines a high-cohesion Eino capability bundle (tools, live state, prompt guide, lifecycle).
type SkillPlugin interface {
	Name() string
	Tags() []string
	Enabled(cfg *gateway.Config) bool
	Tools() []tool.BaseTool
	DirectReturnTools() []string
	LiveState(ctx context.Context, speakerID string) string
	PromptGuide() string
	OnTurnEnd(ctx context.Context, outcome TurnOutcome) (closeDialog bool)
}

// MaxFullToolCount caps the number of tools sent unconditionally to the cloud primary model.
// When offline fallback (local 3B NPU) is active or total tools exceed this cap, SkillSelector prunes to Top-3.
const MaxFullToolCount = 16

// SelectedSkills holds the per-turn pruned plugins, flattened Eino tools, and direct-return map.
type SelectedSkills struct {
	Plugins        []SkillPlugin
	Tools          []tool.BaseTool
	DirectReturn   map[string]struct{}
	ToolToPlugin   map[string]string
}

// SkillSelector chooses which plugins/tools are exposed to Eino for a given turn.
type SkillSelector struct{}

// Select returns all enabled plugin tools when online and total tools <= maxFullTools.
// Otherwise (offline local NPU 3B model or >maxFullTools), it keeps the core memory plugin plus
// the Top-3 plugins scored by lexical tag/name relevance to userText.
func (SkillSelector) Select(ctx context.Context, plugins []SkillPlugin, cfg *gateway.Config, userText string, offline bool) SelectedSkills {
	maxFull := MaxFullToolCount
	if cfg != nil {
		maxFull = cfg.Agent.EffectiveMaxFullTools()
	}
	enabled := make([]SkillPlugin, 0, len(plugins))
	totalTools := 0
	for _, p := range plugins {
		if p == nil || !p.Enabled(cfg) {
			continue
		}
		enabled = append(enabled, p)
		totalTools += len(p.Tools())
	}

	chosen := enabled
	if offline || totalTools > maxFull {
		type scored struct {
			plugin SkillPlugin
			score  int
			order  int
		}
		norm := strings.ToLower(strings.TrimSpace(userText))
		var core []SkillPlugin
		cands := make([]scored, 0, len(enabled))
		for i, p := range enabled {
			if p.Name() == "memory" {
				core = append(core, p)
				continue
			}
			sc := 0
			if norm != "" {
				for _, tag := range p.Tags() {
					t := strings.ToLower(strings.TrimSpace(tag))
					if t != "" && strings.Contains(norm, t) {
						sc += 2
					}
				}
				if strings.Contains(norm, strings.ToLower(p.Name())) {
					sc += 1
				}
			}
			cands = append(cands, scored{plugin: p, score: sc, order: i})
		}
		// Simple stable selection of top-3 (plugin slice is tiny).
		for i := 0; i < len(cands); i++ {
			for j := i + 1; j < len(cands); j++ {
				if cands[j].score > cands[i].score || (cands[j].score == cands[i].score && cands[j].order < cands[i].order) {
					cands[i], cands[j] = cands[j], cands[i]
				}
			}
		}
		chosen = make([]SkillPlugin, 0, len(core)+3)
		chosen = append(chosen, core...)
		limit := 3
		if len(cands) < limit {
			limit = len(cands)
		}
		for i := 0; i < limit; i++ {
			if cands[i].score > 0 || len(chosen) < 3 {
				chosen = append(chosen, cands[i].plugin)
			}
		}
	}

	out := SelectedSkills{
		Plugins:      chosen,
		DirectReturn: make(map[string]struct{}),
		ToolToPlugin: make(map[string]string),
	}
	for _, p := range chosen {
		for _, t := range p.Tools() {
			if t == nil {
				continue
			}
			out.Tools = append(out.Tools, t)
			if info, err := t.Info(ctx); err == nil && info != nil && info.Name != "" {
				out.ToolToPlugin[info.Name] = p.Name()
			}
		}
		for _, name := range p.DirectReturnTools() {
			if strings.TrimSpace(name) != "" {
				out.DirectReturn[strings.TrimSpace(name)] = struct{}{}
			}
		}
	}
	return out
}
