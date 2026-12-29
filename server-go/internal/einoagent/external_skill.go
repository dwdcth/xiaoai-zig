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
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"

	"yinxiang/server-go/internal/gateway"
)

var (
	externalSkillNameRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)
	externalScriptFileRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
)

// ExternalSkillRecord represents one directory inside <baseDir>/skills/ for /admin management.
type ExternalSkillRecord struct {
	Name          string            `json:"name"`
	Enabled       bool              `json:"enabled"`
	Spec          ExternalSkillSpec `json:"spec"`
	SpecJSON      string            `json:"spec_json"`
	SkillMD       string            `json:"skill_md"`
	ScriptName    string            `json:"script_name"`
	ScriptContent string            `json:"script_content"`
	HasError      bool              `json:"has_error,omitempty"`
	Error         string            `json:"error,omitempty"`
}

// ExternalSkillSaveRequest defines the payload accepted when creating or updating a skill via /admin.
type ExternalSkillSaveRequest struct {
	SpecJSON      string `json:"spec_json"`
	SkillMD       string `json:"skill_md"`
	ScriptName    string `json:"script_name"`
	ScriptContent string `json:"script_content"`
}

// ValidateExternalSkillName enforces ^[a-z0-9][a-z0-9_-]{0,39}$ to block path traversal.
func ValidateExternalSkillName(name string) error {
	if !externalSkillNameRe.MatchString(name) {
		return fmt.Errorf("技能名无效（仅允许小写字母/数字开头，字符集 [a-z0-9_-]，长度 1~40）")
	}
	return nil
}

// ValidateExternalScriptFilename enforces a single-layer filename with no path separators or "..".
func ValidateExternalScriptFilename(filename string) error {
	if filename == "" {
		return nil
	}
	if strings.Contains(filename, "..") || strings.ContainsAny(filename, `/\`) || !externalScriptFileRe.MatchString(filename) {
		return fmt.Errorf("脚本文件名无效（仅允许单层文件名，禁止路径分隔符与 ..）")
	}
	return nil
}

func resolveSkillDirSafe(skillsDir, name string) (string, error) {
	if err := ValidateExternalSkillName(name); err != nil {
		return "", err
	}
	base := filepath.Clean(skillsDir)
	if base == "" || base == "." {
		return "", fmt.Errorf("skills 目录未配置")
	}
	target := filepath.Clean(filepath.Join(base, name))
	if filepath.Dir(target) != base {
		return "", fmt.Errorf("技能路径越界")
	}
	return target, nil
}

func detectEntryScriptName(dir string, cmd []string) string {
	for _, arg := range cmd {
		cand := strings.TrimPrefix(strings.TrimSpace(arg), "./")
		if cand == "" || strings.HasPrefix(cand, "-") || strings.ContainsAny(cand, `/\`) || strings.Contains(cand, "..") {
			continue
		}
		if info, err := os.Stat(filepath.Join(dir, cand)); err == nil && !info.IsDir() {
			return cand
		}
	}
	// Fallback: pick first non-manifest, non-SKILL.md file in dir.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		n := ent.Name()
		if n == "skill.json" || n == "SKILL.md" || strings.HasPrefix(n, ".") {
			continue
		}
		return n
	}
	return ""
}

// ListAllExternalSkills scans <skillsDir>/* including disabled skills for /admin visualization and editing.
func ListAllExternalSkills(skillsDir string) ([]ExternalSkillRecord, error) {
	if strings.TrimSpace(skillsDir) == "" {
		return []ExternalSkillRecord{}, nil
	}
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []ExternalSkillRecord{}, nil
		}
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	out := make([]ExternalSkillRecord, 0, len(entries))
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		dir := filepath.Join(skillsDir, ent.Name())
		manifestPath := filepath.Join(dir, "skill.json")
		rawSpec, rerr := os.ReadFile(manifestPath)
		if rerr != nil {
			continue
		}
		rec := ExternalSkillRecord{
			Name:     ent.Name(),
			SpecJSON: string(rawSpec),
		}
		var spec ExternalSkillSpec
		if jerr := json.Unmarshal(rawSpec, &spec); jerr != nil {
			rec.HasError = true
			rec.Error = jerr.Error()
		} else {
			rec.Spec = spec
			rec.Enabled = spec.Enabled == nil || *spec.Enabled
		}
		if md, merr := os.ReadFile(filepath.Join(dir, "SKILL.md")); merr == nil {
			rec.SkillMD = string(md)
		}
		if sn := detectEntryScriptName(dir, rec.Spec.Command); sn != "" {
			rec.ScriptName = sn
			if sc, serr := os.ReadFile(filepath.Join(dir, sn)); serr == nil {
				rec.ScriptContent = string(sc)
			}
		}
		out = append(out, rec)
	}
	return out, nil
}

// SaveExternalSkill creates or updates <skillsDir>/<name>/ with strict path-traversal guards.
func SaveExternalSkill(skillsDir, name string, req ExternalSkillSaveRequest) error {
	dir, err := resolveSkillDirSafe(skillsDir, name)
	if err != nil {
		return err
	}
	rawSpec := strings.TrimSpace(req.SpecJSON)
	if rawSpec == "" {
		return fmt.Errorf("skill.json 内容不能为空")
	}
	if len(rawSpec) > 65536 || len(req.SkillMD) > 65536 || len(req.ScriptContent) > 262144 {
		return fmt.Errorf("技能文件内容超出大小上限")
	}
	var spec ExternalSkillSpec
	if err := json.Unmarshal([]byte(rawSpec), &spec); err != nil {
		return fmt.Errorf("skill.json 格式无效: %w", err)
	}
	if spec.Name == "" {
		spec.Name = name
	} else if strings.TrimSpace(spec.Name) != name {
		return fmt.Errorf("skill.json 中 name (%q) 必须与 URL 技能名 (%q) 一致", spec.Name, name)
	}
	if len(spec.Command) == 0 || strings.TrimSpace(spec.Command[0]) == "" {
		return fmt.Errorf("skill.json 缺少 command 入口命令")
	}
	if len(spec.Parameters) > 0 {
		var js jsonschema.Schema
		if err := json.Unmarshal(spec.Parameters, &js); err != nil {
			return fmt.Errorf("parameters JSON Schema 无效: %w", err)
		}
	}
	scriptName := strings.TrimSpace(req.ScriptName)
	if err := ValidateExternalScriptFilename(scriptName); err != nil {
		return err
	}
	if scriptName == "skill.json" || scriptName == "SKILL.md" {
		return fmt.Errorf("脚本文件名不能覆盖 %s", scriptName)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	prettySpec, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return err
	}
	prettySpec = append(prettySpec, '\n')
	if err := writeFileAtomic(filepath.Join(dir, "skill.json"), prettySpec, 0o644); err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(dir, "SKILL.md"), []byte(req.SkillMD), 0o644); err != nil {
		return err
	}
	if scriptName != "" {
		scriptPath := filepath.Join(dir, scriptName)
		if filepath.Dir(filepath.Clean(scriptPath)) != dir {
			return fmt.Errorf("脚本路径越界")
		}
		if err := writeFileAtomic(scriptPath, []byte(req.ScriptContent), 0o755); err != nil {
			return err
		}
	}
	return nil
}

// TestExternalSkill invokes an external skill directly with argsJSON and returns output + elapsed ms.
func TestExternalSkill(ctx context.Context, skillsDir, name string, argsJSON json.RawMessage) (string, int64, error) {
	dir, err := resolveSkillDirSafe(skillsDir, name)
	if err != nil {
		return "", 0, err
	}
	rawSpec, err := os.ReadFile(filepath.Join(dir, "skill.json"))
	if err != nil {
		return "", 0, fmt.Errorf("未找到技能 %s 的 skill.json", name)
	}
	var spec ExternalSkillSpec
	if err := json.Unmarshal(rawSpec, &spec); err != nil {
		return "", 0, fmt.Errorf("skill.json 解析失败: %w", err)
	}
	spec.Name = strings.TrimSpace(spec.Name)
	if spec.Name == "" {
		spec.Name = name
	}
	if len(spec.Command) == 0 || strings.TrimSpace(spec.Command[0]) == "" {
		return "", 0, fmt.Errorf("技能 %s 缺少 command", name)
	}
	if spec.TimeoutMs <= 0 {
		spec.TimeoutMs = defaultExternalTimeoutMs
	}
	if spec.TimeoutMs > maxExternalTimeoutMs {
		spec.TimeoutMs = maxExternalTimeoutMs
	}
	p, err := newExternalSkillPlugin(dir, spec, "")
	if err != nil {
		return "", 0, err
	}
	argsStr := "{}"
	if len(bytes.TrimSpace(argsJSON)) > 0 {
		if !json.Valid(argsJSON) {
			return "", 0, fmt.Errorf("测试参数 args 不是合法 JSON")
		}
		argsStr = string(bytes.TrimSpace(argsJSON))
	}
	inv := p.tool.(*externalInvokableTool)
	start := time.Now()
	out, runErr := inv.InvokableRun(withSpeakerID(ctx, "admin-test"), argsStr)
	elapsed := time.Since(start).Milliseconds()
	return out, elapsed, runErr
}

const (
	defaultExternalTimeoutMs = 5000
	maxExternalTimeoutMs     = 15000
	maxExternalOutputRunes   = 2000
	maxExternalRawBytes      = 64 << 10
)

// limitedBuffer caps captured subprocess output to avoid OOM from runaway scripts
// while returning len(p), nil so writers never hit spurious SIGPIPE errors.
type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	cap int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.cap - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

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
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	cmd.WaitDelay = 500 * time.Millisecond
	stdout := &limitedBuffer{cap: maxExternalRawBytes}
	stderr := &limitedBuffer{cap: maxExternalRawBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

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
