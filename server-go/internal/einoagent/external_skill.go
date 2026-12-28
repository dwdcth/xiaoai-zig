package einoagent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"

	"yinxiang/server-go/internal/gateway"
)

const (
	defaultExternalTimeoutMs = 5000
	maxExternalTimeoutMs     = 15000
	maxExternalOutputRunes   = 2000
)

// ExternalSkillSpec mirrors skills/<name>/skill.json.
type ExternalSkillSpec struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	Enabled      *bool           `json:"enabled,omitempty"`
	Tags         []string        `json:"tags,omitempty"`
	Command      []string        `json:"command"`
	TimeoutMs    int             `json:"timeout_ms,omitempty"`
	DirectReturn bool            `json:"direct_return,omitempty"`
	Parameters   json.RawMessage `json:"parameters,omitempty"`
}

// ExternalSkillPlugin adapts a directory-based JSON-Lines script skill to SkillPlugin.
type ExternalSkillPlugin struct {
	dir   string
	spec  ExternalSkillSpec
	guide string
	tool  tool.InvokableTool
}

// LoadExternalSkills scans <skillsDir>/*/skill.json (plus optional SKILL.md) and returns enabled plugins.
// Missing directories or malformed entries are skipped gracefully with a warning log.
func LoadExternalSkills(skillsDir string) []SkillPlugin {
	if strings.TrimSpace(skillsDir) == "" {
		return nil
	}
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	var out []SkillPlugin
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		dir := filepath.Join(skillsDir, ent.Name())
		manifestPath := filepath.Join(dir, "skill.json")
		raw, err := os.ReadFile(manifestPath)
		if err != nil {
			continue
		}
		var spec ExternalSkillSpec
		if err := json.Unmarshal(raw, &spec); err != nil {
			log.Printf("⚠️ [eino/ext] skip invalid %s: %v", manifestPath, err)
			continue
		}
		if spec.Enabled != nil && !*spec.Enabled {
			continue
		}
		spec.Name = strings.TrimSpace(spec.Name)
		if spec.Name == "" || len(spec.Command) == 0 || strings.TrimSpace(spec.Command[0]) == "" {
			log.Printf("⚠️ [eino/ext] skip %s: missing name or command", manifestPath)
			continue
		}
		if spec.TimeoutMs <= 0 {
			spec.TimeoutMs = defaultExternalTimeoutMs
		}
		if spec.TimeoutMs > maxExternalTimeoutMs {
			spec.TimeoutMs = maxExternalTimeoutMs
		}
		guide := ""
		if md, merr := os.ReadFile(filepath.Join(dir, "SKILL.md")); merr == nil {
			guide = trimRunes(strings.TrimSpace(string(md)), 600)
		}
		p, err := newExternalSkillPlugin(dir, spec, guide)
		if err != nil {
			log.Printf("⚠️ [eino/ext] skip %s: %v", manifestPath, err)
			continue
		}
		out = append(out, p)
	}
	return out
}

func newExternalSkillPlugin(dir string, spec ExternalSkillSpec, guide string) (*ExternalSkillPlugin, error) {
	info := &schema.ToolInfo{
		Name: spec.Name,
		Desc: spec.Description,
	}
	if len(spec.Parameters) > 0 {
		var js jsonschema.Schema
		if err := json.Unmarshal(spec.Parameters, &js); err != nil {
			return nil, fmt.Errorf("invalid parameters jsonschema: %w", err)
		}
		info.ParamsOneOf = schema.NewParamsOneOfByJSONSchema(&js)
	} else {
		info.ParamsOneOf = schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{})
	}
	t := &externalInvokableTool{
		dir:  dir,
		spec: spec,
		info: info,
	}
	return &ExternalSkillPlugin{
		dir:   dir,
		spec:  spec,
		guide: guide,
		tool:  t,
	}, nil
}

func (p *ExternalSkillPlugin) Name() string                      { return p.spec.Name }
func (p *ExternalSkillPlugin) Tags() []string                    { return p.spec.Tags }
func (p *ExternalSkillPlugin) Enabled(cfg *gateway.Config) bool  { return cfg != nil && cfg.Agent.Enabled }
func (p *ExternalSkillPlugin) Tools() []tool.BaseTool            { return []tool.BaseTool{p.tool} }
func (p *ExternalSkillPlugin) DirectReturnTools() []string {
	if p.spec.DirectReturn {
		return []string{p.spec.Name}
	}
	return nil
}
func (p *ExternalSkillPlugin) LiveState(context.Context, string) string { return "" }
func (p *ExternalSkillPlugin) PromptGuide() string                      { return p.guide }
func (p *ExternalSkillPlugin) OnTurnEnd(context.Context, TurnOutcome) bool { return false }

type externalInvokableTool struct {
	dir  string
	spec ExternalSkillSpec
	info *schema.ToolInfo
}

func (t *externalInvokableTool) Info(context.Context) (*schema.ToolInfo, error) {
	return t.info, nil
}

func (t *externalInvokableTool) InvokableRun(ctx context.Context, argumentsInJSON string, _ ...tool.Option) (string, error) {
	timeout := time.Duration(t.spec.TimeoutMs) * time.Millisecond
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var argsRaw json.RawMessage
	if trimmed := strings.TrimSpace(argumentsInJSON); trimmed != "" && json.Valid([]byte(trimmed)) {
		argsRaw = json.RawMessage(trimmed)
	} else {
		argsRaw = json.RawMessage("{}")
	}
	reqLine, err := json.Marshal(struct {
		Tool      string          `json:"tool"`
		SpeakerID string          `json:"speaker_id"`
		Args      json.RawMessage `json:"args"`
	}{
		Tool:      t.spec.Name,
		SpeakerID: speakerIDFromCtx(ctx),
		Args:      argsRaw,
	})
	if err != nil {
		return "", err
	}
	reqLine = append(reqLine, '\n')

	cmd := exec.CommandContext(runCtx, t.spec.Command[0], t.spec.Command[1:]...)
	cmd.Dir = t.dir
	cmd.Env = safeExternalEnv()
	cmd.Stdin = bytes.NewReader(reqLine)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if runCtx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("外部技能 %s 执行超时（%dms）", t.spec.Name, t.spec.TimeoutMs)
		}
		errTxt := strings.TrimSpace(stderr.String())
		if errTxt == "" {
			errTxt = err.Error()
		}
		return "", fmt.Errorf("外部技能 %s 失败: %s", t.spec.Name, trimRunes(errTxt, 240))
	}

	outStr := strings.TrimSpace(stdout.String())
	if outStr == "" {
		return "", nil
	}
	// Accept JSON-Lines envelope {"ok":true,"result":"..."} or fall back to plain text.
	firstLine := strings.SplitN(outStr, "\n", 2)[0]
	var env struct {
		OK     *bool  `json:"ok"`
		Result string `json:"result"`
		Error  string `json:"error"`
	}
	if json.Unmarshal([]byte(firstLine), &env) == nil && env.OK != nil {
		if !*env.OK {
			msg := strings.TrimSpace(env.Error)
			if msg == "" {
				msg = "外部技能返回失败"
			}
			return "", fmt.Errorf("%s", trimRunes(msg, 240))
		}
		return capRunes(strings.TrimSpace(env.Result), maxExternalOutputRunes), nil
	}
	return capRunes(outStr, maxExternalOutputRunes), nil
}

func safeExternalEnv() []string {
	allow := []string{"PATH", "LANG", "LC_ALL", "LC_CTYPE", "HOME", "TMPDIR", "TZ"}
	env := make([]string, 0, len(allow))
	for _, k := range allow {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	if len(env) == 0 {
		env = append(env, "PATH=/usr/local/bin:/usr/bin:/bin")
	}
	return env
}

func capRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}
