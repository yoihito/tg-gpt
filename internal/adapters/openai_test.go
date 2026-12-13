package adapters

import (
	"encoding/json"
	"testing"

	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
	"vadimgribanov.com/tg-gpt/internal/llm"
)

func TestOpenAIResponseRequestWithToolsPreservesReasoning(t *testing.T) {
	req := toOpenAIResponseRequest(llm.Request{
		Model: "gpt-5.6-terra",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: "search"},
		},
		Tools: []llm.Tool{
			{
				Name:        "web_search",
				Description: "Search the web",
				Parameters:  map[string]any{"type": "object"},
			},
		},
		ToolChoice: llm.ToolChoiceAuto,
	})

	if req.Model != "gpt-5.6-terra" {
		t.Fatalf("model: got %q", req.Model)
	}
	if req.Reasoning.Effort != shared.ReasoningEffortLow {
		t.Fatalf("reasoning effort: got %q, want low", req.Reasoning.Effort)
	}
	if len(req.Tools) != 1 || req.Tools[0].OfFunction == nil {
		t.Fatalf("tools were not converted: %+v", req.Tools)
	}
	if req.Tools[0].OfFunction.Name != "web_search" {
		t.Fatalf("tool name: got %q", req.Tools[0].OfFunction.Name)
	}
}

func TestOpenAIResponseInputMapsToolHistory(t *testing.T) {
	input := toOpenAIResponseInput("gpt-test", []llm.Message{
		{
			Role: llm.RoleAssistant,
			ToolCalls: []llm.ToolCall{
				{ID: "call_1", Name: "web_search", Arguments: `{"query":"test"}`},
			},
		},
		{
			Role: llm.RoleTool,
			ToolResult: &llm.ToolResult{
				CallID: "call_1",
				Name:   "web_search",
				Output: "",
			},
		},
	})

	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got[0]["type"] != "function_call" || got[0]["call_id"] != "call_1" {
		t.Fatalf("function call item: %s", data)
	}
	if got[1]["type"] != "function_call_output" || got[1]["call_id"] != "call_1" || got[1]["output"] != " " {
		t.Fatalf("function output item: %s", data)
	}
}

func TestOpenAIResponseInputMapsVisionParts(t *testing.T) {
	input := toOpenAIResponseInput("gpt-test", []llm.Message{
		{
			Role: llm.RoleUser,
			Parts: []llm.ContentPart{
				{Type: llm.ContentPartText, Text: "what is this?"},
				{Type: llm.ContentPartImageURL, ImageURL: "data:image/jpeg;base64,abc"},
			},
		},
	})

	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var got []struct {
		Content []map[string]any `json:"content"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got[0].Content) != 2 {
		t.Fatalf("vision content: %s", data)
	}
	if got[0].Content[0]["type"] != "input_text" || got[0].Content[1]["type"] != "input_image" {
		t.Fatalf("vision content types: %s", data)
	}
}

func TestOpenAIResponseStreamOutputItemDoneFunctionCall(t *testing.T) {
	data, err := json.Marshal(map[string]any{
		"type":         "response.output_item.done",
		"output_index": 2,
		"item": map[string]any{
			"id":        "fc_test",
			"type":      "function_call",
			"call_id":   "call_1",
			"name":      "web_search",
			"arguments": `{"query":"test"}`,
			"status":    "completed",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var event responses.ResponseStreamEventUnion
	if err := json.Unmarshal(data, &event); err != nil {
		t.Fatal(err)
	}

	adapter := &OpenaiStreamAdapter{}
	converted, ok := adapter.fromResponseStreamEvent(event)
	if !ok || converted.ToolCall == nil {
		t.Fatalf("event was not converted: %+v", converted)
	}
	if converted.ToolCall.ID != "call_1" || converted.ToolCall.Index != 2 || converted.ToolCall.Name != "web_search" {
		t.Fatalf("tool call: %+v", converted.ToolCall)
	}
	if converted.ToolCall.Arguments != `{"query":"test"}` {
		t.Fatalf("tool call arguments: %+v", converted.ToolCall)
	}
}

func TestOpenAIResponseRequestAsksForReasoningAndSetsCacheKey(t *testing.T) {
	req := toOpenAIResponseRequest(llm.Request{Model: "gpt-test", CacheKey: "1:7"})

	if len(req.Include) != 1 || req.Include[0] != responses.ResponseIncludableReasoningEncryptedContent {
		t.Fatalf("include: got %v, want encrypted reasoning", req.Include)
	}
	if req.PromptCacheKey.Value != "1:7" {
		t.Fatalf("prompt cache key: got %q", req.PromptCacheKey.Value)
	}
	if unset := toOpenAIResponseRequest(llm.Request{Model: "gpt-test"}); unset.PromptCacheKey.Valid() {
		t.Fatalf("an empty cache key must not be sent: %q", unset.PromptCacheKey.Value)
	}
}

func TestOpenAIResponseInputReplaysReasoningOnlyToTheModelThatMadeIt(t *testing.T) {
	reasoning := json.RawMessage(`{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"opaque"}`)
	history := []llm.Message{
		{
			Role:          llm.RoleAssistant,
			ToolCalls:     []llm.ToolCall{{ID: "call_1", Name: "web_search", Arguments: "{}"}},
			ProviderState: &llm.ProviderState{Model: "gpt-a", Items: []json.RawMessage{reasoning}},
		},
		{Role: llm.RoleTool, ToolResult: &llm.ToolResult{CallID: "call_1", Name: "web_search", Output: "r"}},
	}

	tests := []struct {
		model     string
		wantTypes []string
	}{
		{"gpt-a", []string{"reasoning", "function_call", "function_call_output"}},
		{"gpt-b", []string{"function_call", "function_call_output"}},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			data, err := json.Marshal(toOpenAIResponseInput(tt.model, history))
			if err != nil {
				t.Fatal(err)
			}
			var got []map[string]any
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tt.wantTypes) {
				t.Fatalf("items: got %s, want types %v", data, tt.wantTypes)
			}
			for i, want := range tt.wantTypes {
				if got[i]["type"] != want {
					t.Fatalf("item %d: got %s, want types %v", i, data, tt.wantTypes)
				}
			}
			if tt.model == "gpt-a" && got[0]["encrypted_content"] != "opaque" {
				t.Fatalf("reasoning item was not sent verbatim: %s", data)
			}
		})
	}
}

func TestOpenAIResponseStreamKeepsReasoningItems(t *testing.T) {
	data := []byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"opaque"}}`)
	var event responses.ResponseStreamEventUnion
	if err := json.Unmarshal(data, &event); err != nil {
		t.Fatal(err)
	}

	converted, ok := (&OpenaiStreamAdapter{}).fromResponseStreamEvent(event)
	if !ok {
		t.Fatal("reasoning item was dropped")
	}
	var item map[string]any
	if err := json.Unmarshal(converted.ProviderItem, &item); err != nil {
		t.Fatalf("provider item: %v (%s)", err, converted.ProviderItem)
	}
	if item["type"] != "reasoning" || item["encrypted_content"] != "opaque" {
		t.Fatalf("provider item: %s", converted.ProviderItem)
	}
}
