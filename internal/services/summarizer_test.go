package services

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"vadimgribanov.com/tg-gpt/internal/llm"
	"vadimgribanov.com/tg-gpt/internal/models"
)

type summaryInputPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

func summaryEvent(t *testing.T, eventType string, payload any) models.TraceEvent {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return models.TraceEvent{EventType: eventType, Payload: data}
}

func TestSummarizerSendsOriginalImages(t *testing.T) {
	image1 := "data:image/jpeg;base64,aW1hZ2Ux"
	image2 := "data:image/png;base64,aW1hZ2Uy"
	text := func(value string) summaryInputPart { return summaryInputPart{Type: "input_text", Text: value} }
	image := func(url string) summaryInputPart {
		return summaryInputPart{Type: "input_image", ImageURL: url, Detail: "auto"}
	}
	cases := []struct {
		name   string
		events []models.TraceEvent
		want   []summaryInputPart
	}{
		{name: "text conversation", events: []models.TraceEvent{
			summaryEvent(t, models.EventTypeUserMsg, models.UserMsgPayload{Content: "Describe this"}),
			summaryEvent(t, models.EventTypeModelMsg, models.ModelMsgPayload{Content: "A description"}),
		}, want: []summaryInputPart{text("User:\n"), text("Describe this"), text("Assistant: A description\n")}},
		{name: "album preserves images and text order", events: []models.TraceEvent{
			summaryEvent(t, models.EventTypeUserMsg, models.UserMsgPayload{MultiContent: []llm.ContentPart{
				{Type: llm.ContentPartText, Text: "Compare these"},
				{Type: llm.ContentPartImageURL, ImageURL: image1},
				{Type: llm.ContentPartText, Text: "Second image"},
				{Type: llm.ContentPartImageURL, ImageURL: image2},
			}}),
			summaryEvent(t, models.EventTypeToolResult, models.ToolResultPayload{Name: "search", Result: "Found context"}),
			summaryEvent(t, models.EventTypeModelMsg, models.ModelMsgPayload{Content: "They differ"}),
		}, want: []summaryInputPart{text("User:\n"), text("Compare these"), image(image1), text("Second image"), image(image2), text("Tool search: Found context\n"), text("Assistant: They differ\n")}},
		{name: "image without caption", events: []models.TraceEvent{
			summaryEvent(t, models.EventTypeUserMsg, models.UserMsgPayload{MultiContent: []llm.ContentPart{{Type: llm.ContentPartImageURL, ImageURL: image1}}}),
		}, want: []summaryInputPart{text("User:\n"), image(image1)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var request struct {
				Model        string `json:"model"`
				Instructions string `json:"instructions"`
				Input        []struct {
					Role    string             `json:"role"`
					Content []summaryInputPart `json:"content"`
				} `json:"input"`
			}
			received := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				received <- json.NewDecoder(r.Body).Decode(&request)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"resp_summary","object":"response","status":"completed","output":[{"id":"msg_summary","type":"message","role":"assistant","content":[{"type":"output_text","text":"  Summary of the dialog.  "}]}]}`))
			}))
			defer server.Close()
			client := openai.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL+"/v1"))
			summary, err := NewSummarizer(&client, "test-vision-model").Summarize(context.Background(), tc.events)
			if err != nil {
				t.Fatal(err)
			}
			if err := <-received; err != nil {
				t.Fatal(err)
			}
			if summary != "Summary of the dialog." {
				t.Fatalf("unexpected summary: %q", summary)
			}
			if request.Model != "test-vision-model" || request.Instructions != summarizerSystemPrompt {
				t.Fatal("summarizer configuration lost")
			}
			if len(request.Input) != 1 || request.Input[0].Role != "user" {
				t.Fatalf("unexpected transcript input: %#v", request.Input)
			}
			if !reflect.DeepEqual(request.Input[0].Content, tc.want) {
				t.Fatalf("got %#v, want %#v", request.Input[0].Content, tc.want)
			}
		})
	}
}

func TestCompactIncludesPreviousSummaryAndNewChunk(t *testing.T) {
	var request struct {
		Instructions string `json:"instructions"`
		Input        []struct {
			Content []summaryInputPart `json:"content"`
		} `json:"input"`
	}
	received := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- json.NewDecoder(r.Body).Decode(&request)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_compact","object":"response","status":"completed","output":[{"id":"msg_compact","type":"message","role":"assistant","content":[{"type":"output_text","text":"  Updated running summary.  "}]}]}`))
	}))
	defer server.Close()
	client := openai.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL+"/v1"))

	events := []models.TraceEvent{
		summaryEvent(t, models.EventTypeUserMsg, models.UserMsgPayload{Content: "what's the weather"}),
		summaryEvent(t, models.EventTypeModelMsg, models.ModelMsgPayload{Content: "sunny"}),
	}
	summary, err := NewSummarizer(&client, "test-model").Compact(context.Background(), "User lives in Krakow.", events)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-received; err != nil {
		t.Fatal(err)
	}
	if summary != "Updated running summary." {
		t.Fatalf("unexpected summary: %q", summary)
	}
	if request.Instructions != compactionSystemPrompt {
		t.Fatal("compaction system prompt lost")
	}
	if len(request.Input) != 1 {
		t.Fatalf("unexpected input: %#v", request.Input)
	}
	content := request.Input[0].Content
	if len(content) < 2 {
		t.Fatalf("expected previous summary and new chunk in input: %#v", content)
	}
	if !strings.Contains(content[0].Text, "User lives in Krakow.") {
		t.Fatalf("expected previous summary in first content part: %#v", content[0])
	}
	foundChunkHeader := false
	for _, part := range content {
		if strings.Contains(part.Text, "New conversation chunk to fold in") {
			foundChunkHeader = true
		}
	}
	if !foundChunkHeader {
		t.Fatalf("expected the new-chunk header, got: %#v", content)
	}
}

func TestCompactSkipsEmptyTranscriptReturnsPreviousSummary(t *testing.T) {
	// A nil client ensures an empty/invalid transcript returns before any API request.
	summarizer := NewSummarizer(nil, "test")
	summary, err := summarizer.Compact(context.Background(), "previous summary", nil)
	if err != nil {
		t.Fatal(err)
	}
	if summary != "previous summary" {
		t.Fatalf("expected previous summary to pass through unchanged, got %q", summary)
	}
}

func TestSummarizerSkipsEmptyTranscript(t *testing.T) {
	// A nil client ensures empty/invalid traces return before making an API request.
	summarizer := NewSummarizer(nil, "test")
	for _, events := range [][]models.TraceEvent{
		nil,
		{{EventType: models.EventTypeUserMsg, Payload: json.RawMessage(`{`)}},
		{summaryEvent(t, models.EventTypeUserMsg, models.UserMsgPayload{MultiContent: []llm.ContentPart{
			{Type: llm.ContentPartText, Text: "  "}, {Type: llm.ContentPartImageURL, ImageURL: ""},
		}})},
	} {
		summary, err := summarizer.Summarize(context.Background(), events)
		if err != nil || summary != "" {
			t.Fatalf("got %q, %v", summary, err)
		}
	}
}

func TestRenderSummaryContentIncludesNotifiedMessages(t *testing.T) {
	events := []models.TraceEvent{
		summaryEvent(t, models.EventTypeUserMsg, models.UserMsgPayload{Content: "[Scheduled reminder action triggered]"}),
		summaryEvent(t, models.EventTypeModelMsg, models.ModelMsgPayload{ToolCalls: []llm.ToolCall{
			{ID: "c1", Name: "web_search", Arguments: `{"query":"flight prices"}`},
		}}),
		summaryEvent(t, models.EventTypeToolResult, models.ToolResultPayload{ToolCallID: "c1", Name: "web_search", Result: "results"}),
		summaryEvent(t, models.EventTypeModelMsg, models.ModelMsgPayload{ToolCalls: []llm.ToolCall{
			{ID: "c2", Name: "notify_user", Arguments: `{"message":"Prices dropped to $300"}`},
		}}),
		summaryEvent(t, models.EventTypeToolResult, models.ToolResultPayload{ToolCallID: "c2", Name: "notify_user", Result: "Message queued for delivery."}),
	}
	events[3].CreatedAt = time.Date(2026, 11, 17, 9, 30, 0, 0, time.UTC).Unix()

	var texts []string
	for _, part := range renderSummaryContent(events) {
		if part.OfInputText != nil {
			texts = append(texts, part.OfInputText.Text)
		}
	}
	joined := strings.Join(texts, "")
	for _, want := range []string{
		`Assistant called web_search({"query":"flight prices"})`,
		"Assistant notified the user at 2026-11-17 09:30 UTC: Prices dropped to $300",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in transcript, got:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "Message queued for delivery.") {
		t.Fatalf("expected notify_user's delivery ack to be omitted, got:\n%s", joined)
	}
}
