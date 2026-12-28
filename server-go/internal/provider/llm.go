package provider

import "context"

// Chat message role constants compatible with OpenAI Chat Completions.
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
)

// ToolFunctionDef describes a callable JSON-schema function for OpenAI-compatible tool calling.
type ToolFunctionDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// ToolDefinition wraps a ToolFunctionDef in OpenAI's tool schema envelope.
type ToolDefinition struct {
	Type     string          `json:"type"` // "function"
	Function ToolFunctionDef `json:"function"`
}

// ToolCallFunction holds the invoked function name and JSON arguments string.
type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolCall represents a single model-issued function call.
type ToolCall struct {
	Index    int              `json:"index,omitempty"`
	ID       string           `json:"id"`
	Type     string           `json:"type"` // "function"
	Function ToolCallFunction `json:"function"`
}

// ChatMessage represents a single turn in a chat completion request.
type ChatMessage struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// ChatRequest configures a streaming chat completion request.
type ChatRequest struct {
	Model       string
	Messages    []ChatMessage
	Tools       []ToolDefinition
	Temperature *float64
	MaxTokens   int
	SessionKey  string
	SpeakerID   string
	IsFollowUp  bool
}

// ChatChunk carries an incremental token delta or completed tool calls from a streaming LLM response.
type ChatChunk struct {
	Content      string
	FinishReason string
	ToolCalls    []ToolCall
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
