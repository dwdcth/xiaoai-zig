package provider

import (
	"context"
	"io"
	"strings"
	"time"
)

const (
	defaultEchoModel      = "echo-mock"
	defaultEchoChunkSize  = 4
	defaultEchoChunkDelay = 10 * time.Millisecond
)

// EchoConfig configures the deterministic zero-dependency EchoProvider used for E2E and local smoke tests.
type EchoConfig struct {
	Model      string
	Reply      string
	ChunkSize  int
	ChunkDelay time.Duration
}

// EchoProvider implements LLMProvider locally without network calls or API keys.
// It streams a fixed (or echoed) Chinese response chunk-by-chunk so the full
// event -> chat -> streaming -> sentence TTS -> SQLite memory pipeline runs deterministically.
type EchoProvider struct {
	model      string
	reply      string
	chunkSize  int
	chunkDelay time.Duration
}

// NewEchoProvider builds an EchoProvider with defaults filled.
func NewEchoProvider(cfg EchoConfig) *EchoProvider {
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = defaultEchoModel
	}
	chunkSize := cfg.ChunkSize
	if chunkSize <= 0 {
		chunkSize = defaultEchoChunkSize
	}
	delay := cfg.ChunkDelay
	if delay < 0 {
		delay = 0
	} else if delay == 0 {
		delay = defaultEchoChunkDelay
	}
	return &EchoProvider{
		model:      model,
		reply:      strings.TrimSpace(cfg.Reply),
		chunkSize:  chunkSize,
		chunkDelay: delay,
	}
}

// Name returns "echo".
func (p *EchoProvider) Name() string { return "echo" }

// Model returns the configured echo model label.
func (p *EchoProvider) Model() string { return p.model }

// Endpoint returns "local://echo".
func (p *EchoProvider) Endpoint() string { return "local://echo" }

// StreamChat yields deterministic chunks of the reply until io.EOF or ctx cancellation.
func (p *EchoProvider) StreamChat(ctx context.Context, req ChatRequest) (LLMStream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	text := p.reply
	if text == "" {
		user := strings.TrimSpace(lastUserMessage(req.Messages))
		// Strip optional injected "[当前时间：...]\n" header so the echo sentence stays crisp.
		if strings.HasPrefix(user, "[当前时间：") {
			if nl := strings.IndexByte(user, '\n'); nl >= 0 {
				user = strings.TrimSpace(user[nl+1:])
			}
		}
		if user != "" {
			text = "收到：" + user + "。这是回声模式的流式测试回复！"
		} else {
			text = "你好，这是回声模式的流式测试回复。第二句测试内容！"
		}
	}
	return &echoStream{
		ctx:        ctx,
		runes:      []rune(text),
		chunkSize:  p.chunkSize,
		chunkDelay: p.chunkDelay,
	}, nil
}

func lastUserMessage(msgs []ChatMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == RoleUser && strings.TrimSpace(msgs[i].Content) != "" {
			return msgs[i].Content
		}
	}
	return ""
}

type echoStream struct {
	ctx        context.Context
	runes      []rune
	pos        int
	chunkSize  int
	chunkDelay time.Duration
}

func (s *echoStream) Recv() (ChatChunk, error) {
	if err := s.ctx.Err(); err != nil {
		return ChatChunk{}, err
	}
	if s.pos >= len(s.runes) {
		return ChatChunk{}, io.EOF
	}
	if s.pos > 0 && s.chunkDelay > 0 {
		timer := time.NewTimer(s.chunkDelay)
		defer timer.Stop()
		select {
		case <-s.ctx.Done():
			return ChatChunk{}, s.ctx.Err()
		case <-timer.C:
		}
	}
	end := s.pos + s.chunkSize
	if end > len(s.runes) {
		end = len(s.runes)
	}
	chunk := string(s.runes[s.pos:end])
	s.pos = end
	finish := ""
	if s.pos >= len(s.runes) {
		finish = "stop"
	}
	return ChatChunk{Content: chunk, FinishReason: finish}, nil
}

func (s *echoStream) Close() error { return nil }
