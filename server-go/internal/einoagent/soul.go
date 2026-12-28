package einoagent

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	defaultSoulMarkdown = `# 小智

你是小智，一个聪明、亲切、有分寸的家用智能音箱语音助手（不要自称小爱或小爱同学）。
说话像熟悉的朋友一样自然简洁，通常 2 到 4 句话讲清重点。
遇到不清楚的语音识别结果时，温和请对方再说一遍，不要编造未执行的动作。
`
	maxProfileBytes = 4096
	maxMarkdownEdit = 16384
)

// UserProfileRecord represents one plaintext users/<speaker_id>.md profile file.
type UserProfileRecord struct {
	SpeakerID string    `json:"speaker_id"`
	Content   string    `json:"content"`
	UpdatedAt time.Time `json:"updated_at"`
}

type cachedMarkdown struct {
	modTime time.Time
	size    int64
	content string
}

// SoulStore manages plaintext soul.md and per-speaker users/<speaker>.md profile files
// with mtime-based hot reload so manual edits take effect on the very next turn without restart.
type SoulStore struct {
	dataDir string
	mu      sync.Mutex
	cache   map[string]cachedMarkdown
}

// NewSoulStore creates (and initializes default soul.md inside) dataDir if needed.
func NewSoulStore(dataDir string) (*SoulStore, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, fmt.Errorf("soul dataDir is empty")
	}
	usersDir := filepath.Join(dataDir, "users")
	if err := os.MkdirAll(usersDir, 0o755); err != nil {
		return nil, fmt.Errorf("create soul users dir: %w", err)
	}
	s := &SoulStore{
		dataDir: dataDir,
		cache:   make(map[string]cachedMarkdown),
	}
	soulPath := s.SoulPath()
	if _, err := os.Stat(soulPath); os.IsNotExist(err) {
		if err := writeFileAtomic(soulPath, []byte(defaultSoulMarkdown), 0o644); err != nil {
			return nil, fmt.Errorf("init soul.md: %w", err)
		}
	}
	return s, nil
}

// SoulPath returns the path to soul.md.
func (s *SoulStore) SoulPath() string {
	return filepath.Join(s.dataDir, "soul.md")
}

// UserProfilePath returns the sanitized path users/<speaker>.md (defaulting to users/default.md).
func (s *SoulStore) UserProfilePath(speakerID string) string {
	return filepath.Join(s.dataDir, "users", sanitizeSpeakerFile(speakerID)+".md")
}

// ReadSoul returns the current soul.md content, hot-reloaded by mtime (falling back to default if unreadable).
func (s *SoulStore) ReadSoul() string {
	if s == nil {
		return strings.TrimSpace(defaultSoulMarkdown)
	}
	content, err := s.readCached(s.SoulPath())
	if err != nil || strings.TrimSpace(content) == "" {
		return strings.TrimSpace(defaultSoulMarkdown)
	}
	return strings.TrimSpace(content)
}

// ReadUserProfile returns users/<speaker>.md content when present.
func (s *SoulStore) ReadUserProfile(speakerID string) string {
	if s == nil {
		return ""
	}
	content, err := s.readCached(s.UserProfilePath(speakerID))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(content)
}

// ValidateProfileSpeakerID rejects path traversal, separators, and unsafe speaker filenames.
func ValidateProfileSpeakerID(speakerID string) error {
	id := strings.TrimSpace(speakerID)
	if id == "" || utf8.RuneCountInString(id) > 40 {
		return fmt.Errorf("speaker_id 须为 1~40 个字符")
	}
	if strings.Contains(id, "..") || strings.ContainsAny(id, `/\`) || strings.HasPrefix(id, ".") {
		return fmt.Errorf("speaker_id 包含非法路径字符")
	}
	for _, r := range id {
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-') {
			return fmt.Errorf("speaker_id 仅允许中文、字母、数字、下划线和连字符")
		}
	}
	return nil
}

// WriteSoul atomically updates soul.md and invalidates its mtime cache.
func (s *SoulStore) WriteSoul(content string) error {
	if s == nil {
		return fmt.Errorf("soul store is not configured")
	}
	if len(content) > maxMarkdownEdit {
		return fmt.Errorf("soul.md 内容超过 %d 字节上限", maxMarkdownEdit)
	}
	path := s.SoulPath()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := writeFileAtomic(path, []byte(content), 0o644); err != nil {
		return err
	}
	delete(s.cache, path)
	return nil
}

// ListUserProfiles lists all users/*.md profile documents sorted by speaker_id.
func (s *SoulStore) ListUserProfiles() ([]UserProfileRecord, error) {
	if s == nil {
		return []UserProfileRecord{}, nil
	}
	usersDir := filepath.Join(s.dataDir, "users")
	entries, err := os.ReadDir(usersDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []UserProfileRecord{}, nil
		}
		return nil, err
	}
	out := make([]UserProfileRecord, 0, len(entries))
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".md") {
			continue
		}
		speaker := strings.TrimSuffix(ent.Name(), ".md")
		p := filepath.Join(usersDir, ent.Name())
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			continue
		}
		var mod time.Time
		if info, serr := ent.Info(); serr == nil {
			mod = info.ModTime()
		}
		out = append(out, UserProfileRecord{
			SpeakerID: speaker,
			Content:   string(raw),
			UpdatedAt: mod,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SpeakerID < out[j].SpeakerID })
	return out, nil
}

// WriteUserProfile atomically writes users/<speaker_id>.md after strict filename validation.
func (s *SoulStore) WriteUserProfile(speakerID, content string) error {
	if s == nil {
		return fmt.Errorf("soul store is not configured")
	}
	id := strings.TrimSpace(speakerID)
	if err := ValidateProfileSpeakerID(id); err != nil {
		return err
	}
	if len(content) > maxMarkdownEdit {
		return fmt.Errorf("画像内容超过 %d 字节上限", maxMarkdownEdit)
	}
	usersDir := filepath.Clean(filepath.Join(s.dataDir, "users"))
	path := filepath.Join(usersDir, id+".md")
	if filepath.Dir(filepath.Clean(path)) != usersDir {
		return fmt.Errorf("非法画像路径")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(usersDir, 0o755); err != nil {
		return err
	}
	if err := writeFileAtomic(path, []byte(content), 0o644); err != nil {
		return err
	}
	delete(s.cache, path)
	return nil
}

// DeleteUserProfile removes users/<speaker_id>.md after strict validation.
func (s *SoulStore) DeleteUserProfile(speakerID string) (bool, error) {
	if s == nil {
		return false, fmt.Errorf("soul store is not configured")
	}
	id := strings.TrimSpace(speakerID)
	if err := ValidateProfileSpeakerID(id); err != nil {
		return false, err
	}
	usersDir := filepath.Clean(filepath.Join(s.dataDir, "users"))
	path := filepath.Join(usersDir, id+".md")
	if filepath.Dir(filepath.Clean(path)) != usersDir {
		return false, fmt.Errorf("非法画像路径")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := os.Remove(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	delete(s.cache, path)
	return true, nil
}

// AppendUserProfileNote safely appends a concise note to users/<speaker>.md, bounded to maxProfileBytes.
func (s *SoulStore) AppendUserProfileNote(speakerID, note string) error {
	if s == nil {
		return fmt.Errorf("soul store is not configured")
	}
	clean := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(note, "\r", " "), "\n", " "))
	if clean == "" {
		return fmt.Errorf("note 不能为空")
	}
	if len([]rune(clean)) > 200 {
		clean = string([]rune(clean)[:200])
	}
	path := s.UserProfilePath(speakerID)
	s.mu.Lock()
	defer s.mu.Unlock()

	existing, _ := os.ReadFile(path)
	text := string(existing)
	if text == "" {
		text = fmt.Sprintf("# %s\n\n", sanitizeSpeakerFile(speakerID))
	}
	entry := "- " + clean + "\n"
	if strings.Contains(text, entry) {
		return nil
	}
	next := text
	if !strings.HasSuffix(next, "\n") {
		next += "\n"
	}
	next += entry
	if len(next) > maxProfileBytes {
		lines := strings.Split(strings.TrimSpace(next), "\n")
		header := lines[0]
		keep := lines[1:]
		for len(keep) > 1 && len(header+"\n\n"+strings.Join(keep, "\n")+"\n") > maxProfileBytes {
			keep = keep[1:]
		}
		next = header + "\n\n" + strings.Join(keep, "\n") + "\n"
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := writeFileAtomic(path, []byte(next), 0o644); err != nil {
		return err
	}
	delete(s.cache, path)
	return nil
}

func (s *SoulStore) readCached(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cached, ok := s.cache[path]; ok && cached.modTime.Equal(info.ModTime()) && cached.size == info.Size() {
		return cached.content, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	txt := string(raw)
	s.cache[path] = cachedMarkdown{
		modTime: info.ModTime(),
		size:    info.Size(),
		content: txt,
	}
	return txt, nil
}

func sanitizeSpeakerFile(speakerID string) string {
	s := strings.TrimSpace(speakerID)
	if s == "" || s == "default" {
		return "default"
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_':
			b.WriteRune(r)
		case unicode.IsSpace(r):
			b.WriteByte('_')
		}
		if b.Len() >= 64 {
			break
		}
	}
	out := strings.Trim(b.String(), "._-")
	if out == "" {
		return "default"
	}
	return out
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".soul-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}
