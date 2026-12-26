package provider

import "context"

// Chat message role constants compatible with OpenAI Chat Completions.
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// ChatMessage represents a single turn in a chat completion request.
type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ChatRequest configures a streaming chat completion request.
type ChatRequest struct {
	Model       string
	Messages    []ChatMessage
	Temperature *float64
	MaxTokens   int
	SessionKey  string
	SpeakerID   string
}

// ChatChunk carries an incremental token delta from a streaming LLM response.
type ChatChunk struct {
	Content      string
	FinishReason string
}

// LLMStream yields streaming ChatChunk values until io.EOF.
type LLMStream interface {
	Recv() (ChatChunk, error)
	Close() error
}

// LLMProvider abstracts streaming language model backends.
type LLMProvider interface {
	Name() string
	StreamChat(ctx context.Context, req ChatRequest) (LLMStream, error)
}

// LLMProviderMetadata is optionally implemented by LLMProviders that expose model and endpoint metadata.
type LLMProviderMetadata interface {
	Model() string
	Endpoint() string
}

// LLMCloser is optionally implemented by LLMProviders holding closeable transport resources.
type LLMCloser interface {
	Close() error
}

// TTSProvider abstracts optional server-side text-to-speech synthesis backends.
type TTSProvider interface {
	Name() string
	Synthesize(ctx context.Context, text string) ([]byte, error)
}

// STTProvider abstracts optional server-side speech-to-text transcription backends.
type STTProvider interface {
	Name() string
	Transcribe(ctx context.Context, pcm []byte, sampleRate int) (string, error)
}
