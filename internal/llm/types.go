package llm

import (
	"context"
	"encoding/json"
)

type Provider string

const (
	ProviderOpenAI    Provider = "openai"
	ProviderAnthropic Provider = "anthropic"
	ProviderGemini    Provider = "gemini"
	ProviderDeepInfra Provider = "deepinfra"
)

type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

type ContentPartType string

const (
	ContentPartText     ContentPartType = "text"
	ContentPartImageURL ContentPartType = "image_url"
)

type ContentPart struct {
	Type     ContentPartType `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL string          `json:"image_url,omitempty"`
}

func (p *ContentPart) UnmarshalJSON(data []byte) error {
	var raw struct {
		Type     ContentPartType `json:"type"`
		Text     string          `json:"text,omitempty"`
		ImageURL json.RawMessage `json:"image_url,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.Type = raw.Type
	p.Text = raw.Text
	if len(raw.ImageURL) > 0 {
		var url string
		if err := json.Unmarshal(raw.ImageURL, &url); err == nil {
			p.ImageURL = url
		} else {
			var obj struct {
				URL string `json:"url"`
			}
			if err := json.Unmarshal(raw.ImageURL, &obj); err != nil {
				return err
			}
			p.ImageURL = obj.URL
		}
	}
	return nil
}

type Message struct {
	Role       Role          `json:"role"`
	Content    string        `json:"content,omitempty"`
	Parts      []ContentPart `json:"parts,omitempty"`
	ToolCalls  []ToolCall    `json:"tool_calls,omitempty"`
	ToolResult *ToolResult   `json:"tool_result,omitempty"`
	// ProviderItems holds opaque items the provider returned alongside an assistant
	// message (e.g. OpenAI encrypted reasoning) that must be sent back on later calls.
	ProviderItems *ProviderItems `json:"provider_state,omitempty"`
}

// ProviderItems is provider output replayed verbatim, only to the model that produced
// it: another model can't read it (encrypted reasoning is model-specific).
type ProviderItems struct {
	Model string            `json:"model"`
	Items []json.RawMessage `json:"items"`
}

type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
	Strict      bool           `json:"strict,omitempty"`
	// StatusMessage, if set, is shown to the user while this tool is running (e.g.
	// "Searching..."). It's local UI metadata, never sent to the provider.
	StatusMessage string `json:"-"`
	// ReadsUntrusted marks a tool whose output is untrusted external content (web
	// pages). Once one runs, the turn is tainted: see PersistsState.
	ReadsUntrusted bool `json:"-"`
	// PersistsState marks a tool that persists something into later prompts or runs
	// (memories, facts, reminders). It is refused in a tainted turn, so injected
	// content can't plant itself; the user can ask again in their next message.
	PersistsState bool `json:"-"`
}

type ToolChoice string

const (
	ToolChoiceAuto ToolChoice = "auto"
	ToolChoiceNone ToolChoice = "none"
)

type Request struct {
	Model      string
	Messages   []Message
	Tools      []Tool
	ToolChoice ToolChoice
	// CacheKey groups requests sharing a prompt prefix so the provider routes them to
	// the same prompt cache (OpenAI prompt_cache_key). Empty means unset.
	CacheKey string
}

type ToolCall struct {
	ID        string `json:"id"`
	Index     int    `json:"index,omitempty"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

func (c *ToolCall) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID        string `json:"id"`
		Index     *int   `json:"index,omitempty"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
		Function  *struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	c.ID = raw.ID
	if raw.Index != nil {
		c.Index = *raw.Index
	}
	c.Name = raw.Name
	c.Arguments = raw.Arguments
	if raw.Function != nil {
		if c.Name == "" {
			c.Name = raw.Function.Name
		}
		if c.Arguments == "" {
			c.Arguments = raw.Function.Arguments
		}
	}
	return nil
}

type ToolResult struct {
	CallID string `json:"call_id"`
	Name   string `json:"name"`
	Output string `json:"output"`
}

type Usage struct {
	InputTokens int64
	// CachedInputTokens is the portion of InputTokens served from the provider's prompt
	// cache (OpenAI: input_tokens_details.cached_tokens). 0 means either nothing was
	// cached or the provider/adapter doesn't report it (e.g. Anthropic today, which has
	// no cache_control breakpoints configured).
	CachedInputTokens int64
	OutputTokens      int64
}

type StreamEvent struct {
	TextDelta string
	ToolCall  *ToolCall
	ToolCalls []ToolCall
	Usage     *Usage
	// ProviderItem is an opaque output item to keep with the message (see ProviderItems).
	ProviderItem json.RawMessage
	Done         bool
}

type Capabilities struct {
	FunctionTools bool
	Vision        bool
	ToolChoice    bool
}

type Client interface {
	Provider() Provider
	Capabilities(model string) Capabilities
	Stream(ctx context.Context, req Request) (Stream, error)
}

type Stream interface {
	Next() bool
	Event() StreamEvent
	Err() error
	Close() error
}
