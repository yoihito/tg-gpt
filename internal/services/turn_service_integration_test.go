package services

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"vadimgribanov.com/tg-gpt/internal/database"
	"vadimgribanov.com/tg-gpt/internal/llm"
	"vadimgribanov.com/tg-gpt/internal/models"
	"vadimgribanov.com/tg-gpt/internal/repositories"
)

func TestTurnServiceIntegrationSimpleTextTurnPersistsTraceAndUsage(t *testing.T) {
	h := newTurnServiceIntegrationHarness(t, [][]llm.StreamEvent{
		{
			{Usage: &llm.Usage{InputTokens: 3, OutputTokens: 4}},
			{TextDelta: "Hello"},
			{TextDelta: ", Vadim."},
		},
	})

	err := h.runChatTurn(t, 101, llm.Message{
		Role:    llm.RoleUser,
		Content: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}

	events := h.traceEvents(t, testDialogID)
	if len(events) != 2 {
		t.Fatalf("trace events len: got %d want 2: %#v", len(events), events)
	}
	if events[0].EventType != models.EventTypeUserMsg {
		t.Fatalf("first event type: got %q", events[0].EventType)
	}
	userPayload := decodePayload[models.UserMsgPayload](t, events[0].Payload)
	if userPayload.Content != "hello" {
		t.Fatalf("user content: got %q", userPayload.Content)
	}
	if events[0].TgMessageID == nil || *events[0].TgMessageID != 101 {
		t.Fatalf("user tg message id: got %#v", events[0].TgMessageID)
	}

	if events[1].EventType != models.EventTypeModelMsg {
		t.Fatalf("second event type: got %q", events[1].EventType)
	}
	modelPayload := decodePayload[models.ModelMsgPayload](t, events[1].Payload)
	if modelPayload.Content != "Hello, Vadim." {
		t.Fatalf("assistant content: got %q", modelPayload.Content)
	}

	updated, err := h.userRepo.GetUser(h.user.Id)
	if err != nil {
		t.Fatal(err)
	}
	if updated.NumberOfInputTokens != 3 || updated.NumberOfOutputTokens != 4 {
		t.Fatalf("usage: got input=%d output=%d", updated.NumberOfInputTokens, updated.NumberOfOutputTokens)
	}
}

func TestTurnServiceIntegrationToolLoopPersistsProtocolOrderedTrace(t *testing.T) {
	h := newTurnServiceIntegrationHarness(t, [][]llm.StreamEvent{
		{
			{ToolCalls: []llm.ToolCall{{
				ID:        "call_1",
				Index:     0,
				Name:      "list_memories",
				Arguments: "{}",
			}}},
		},
		{
			{TextDelta: "You have no saved preferences."},
		},
	})

	err := h.runChatTurn(t, 201, llm.Message{
		Role:    llm.RoleUser,
		Content: "what do you remember?",
	})
	if err != nil {
		t.Fatal(err)
	}

	events := h.traceEvents(t, testDialogID)
	if len(events) != 4 {
		t.Fatalf("trace events len: got %d want 4: %#v", len(events), events)
	}
	wantTypes := []string{
		models.EventTypeUserMsg,
		models.EventTypeModelMsg,
		models.EventTypeToolResult,
		models.EventTypeModelMsg,
	}
	for i, want := range wantTypes {
		if events[i].EventType != want {
			t.Fatalf("event %d type: got %q want %q", i, events[i].EventType, want)
		}
	}

	toolCallPayload := decodePayload[models.ModelMsgPayload](t, events[1].Payload)
	if len(toolCallPayload.ToolCalls) != 1 || toolCallPayload.ToolCalls[0].Name != "list_memories" {
		t.Fatalf("tool call payload: %#v", toolCallPayload)
	}
	toolResultPayload := decodePayload[models.ToolResultPayload](t, events[2].Payload)
	if toolResultPayload.ToolCallID != "call_1" || toolResultPayload.Name != "list_memories" {
		t.Fatalf("tool result payload: %#v", toolResultPayload)
	}
	finalPayload := decodePayload[models.ModelMsgPayload](t, events[3].Payload)
	if finalPayload.Content != "You have no saved preferences." {
		t.Fatalf("final content: got %q", finalPayload.Content)
	}

	requests := h.llmClient.requestsSnapshot()
	if len(requests) != 2 {
		t.Fatalf("llm requests: got %d want 2", len(requests))
	}
	second := requests[1].Messages
	if len(second) < 4 {
		t.Fatalf("second request messages too short: %#v", second)
	}
	gotSuffix := second[len(second)-3:]
	if gotSuffix[0].Role != llm.RoleUser || gotSuffix[1].Role != llm.RoleAssistant || gotSuffix[2].Role != llm.RoleTool {
		t.Fatalf("second request suffix roles: %#v", gotSuffix)
	}
	if len(gotSuffix[1].ToolCalls) != 1 || gotSuffix[1].ToolCalls[0].ID != "call_1" {
		t.Fatalf("second request tool call: %#v", gotSuffix[1])
	}
	if gotSuffix[2].ToolResult == nil || gotSuffix[2].ToolResult.CallID != "call_1" {
		t.Fatalf("second request tool result: %#v", gotSuffix[2])
	}
}

func TestTurnServiceIntegrationReasoningIsStoredAndReplayedOnLaterTurns(t *testing.T) {
	reasoning := json.RawMessage(`{"type":"reasoning","id":"rs_1"}`)
	h := newTurnServiceIntegrationHarness(t, [][]llm.StreamEvent{
		{{ProviderItem: reasoning}, {TextDelta: "first answer"}},
		{{TextDelta: "second answer"}},
	})

	if err := h.runChatTurn(t, 301, llm.Message{Role: llm.RoleUser, Content: "first"}); err != nil {
		t.Fatal(err)
	}
	if err := h.runChatTurn(t, 302, llm.Message{Role: llm.RoleUser, Content: "second"}); err != nil {
		t.Fatal(err)
	}

	requests := h.llmClient.requestsSnapshot()
	if len(requests) != 2 {
		t.Fatalf("llm requests: got %d want 2", len(requests))
	}
	var replayed *llm.Message
	for i, msg := range requests[1].Messages {
		if msg.Role == llm.RoleAssistant && msg.Content == "first answer" {
			replayed = &requests[1].Messages[i]
		}
	}
	if replayed == nil {
		t.Fatalf("first answer was not replayed: %#v", requests[1].Messages)
	}
	if replayed.ProviderItems == nil || len(replayed.ProviderItems.Items) != 1 ||
		string(replayed.ProviderItems.Items[0]) != string(reasoning) {
		t.Fatalf("reasoning was not replayed from the trace: %#v", replayed.ProviderItems)
	}
}

func TestTurnServiceIntegrationToolErrorContinuesTurn(t *testing.T) {
	h := newTurnServiceIntegrationHarness(t, [][]llm.StreamEvent{
		{
			{ToolCalls: []llm.ToolCall{{
				ID:        "call_1",
				Index:     0,
				Name:      "save_memory",
				Arguments: "not json",
			}}},
		},
		{
			{TextDelta: "Sorry, let me try that again."},
		},
	})

	err := h.runChatTurn(t, 401, llm.Message{
		Role:    llm.RoleUser,
		Content: "remember something",
	})
	if err != nil {
		t.Fatalf("expected the turn to survive a malformed tool call, got: %v", err)
	}
	if resp := h.finalAnswer(t); resp != "Sorry, let me try that again." {
		t.Fatalf("final response: got %q", resp)
	}

	events := h.traceEvents(t, testDialogID)
	wantTypes := []string{
		models.EventTypeUserMsg,
		models.EventTypeModelMsg,
		models.EventTypeToolResult,
		models.EventTypeModelMsg,
	}
	if len(events) != len(wantTypes) {
		t.Fatalf("trace events len: got %d want %d: %#v", len(events), len(wantTypes), events)
	}
	for i, want := range wantTypes {
		if events[i].EventType != want {
			t.Fatalf("event %d type: got %q want %q", i, events[i].EventType, want)
		}
	}
	toolResultPayload := decodePayload[models.ToolResultPayload](t, events[2].Payload)
	if toolResultPayload.ToolCallID != "call_1" || toolResultPayload.Result == "" {
		t.Fatalf("tool result payload: %#v", toolResultPayload)
	}

	requests := h.llmClient.requestsSnapshot()
	if len(requests) != 2 {
		t.Fatalf("llm requests: got %d want 2", len(requests))
	}
}

func TestTurnServiceIntegrationMaxToolIterationsStopsTurnGracefully(t *testing.T) {
	streams := make([][]llm.StreamEvent, 0, maxSteps)
	for i := 0; i < maxSteps; i++ {
		streams = append(streams, []llm.StreamEvent{
			{ToolCalls: []llm.ToolCall{{
				ID:        fmt.Sprintf("call_%d", i),
				Index:     0,
				Name:      "list_memories",
				Arguments: "{}",
			}}},
		})
	}
	h := newTurnServiceIntegrationHarness(t, streams)

	err := h.runChatTurn(t, 501, llm.Message{
		Role:    llm.RoleUser,
		Content: "keep looping forever",
	})
	if err != nil {
		t.Fatalf("expected a graceful stop at the iteration cap, got error: %v", err)
	}
	if resp := h.finalAnswer(t); resp != stepLimitMessage {
		t.Fatalf("expected the iteration-cap notice as the final answer, got %q", resp)
	}

	requests := h.llmClient.requestsSnapshot()
	if len(requests) != maxSteps {
		t.Fatalf("llm requests: got %d want %d (cap should stop before requesting again)", len(requests), maxSteps)
	}
}

func TestTurnServiceIntegrationRetryReplacesOnlyTheFinalAnswer(t *testing.T) {
	h := newTurnServiceIntegrationHarness(t, [][]llm.StreamEvent{
		{{TextDelta: "first answer"}},
		{{TextDelta: "retry answer"}},
	})

	err := h.runChatTurn(t, 301, llm.Message{
		Role:    llm.RoleUser,
		Content: "try this",
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := h.turnService.RegenerateAnswer(context.Background(), h.user, testDialogID, 302); err != nil {
		t.Fatal(err)
	}

	events := h.traceEvents(t, testDialogID)
	if len(events) != 2 {
		t.Fatalf("trace events len after retry: got %d want 2: %#v", len(events), events)
	}
	if got := decodePayload[models.UserMsgPayload](t, events[0].Payload).Content; got != "try this" {
		t.Fatalf("expected the user's message kept, got %q", got)
	}
	if got := decodePayload[models.ModelMsgPayload](t, events[1].Payload).Content; got != "retry answer" {
		t.Fatalf("final retry content: got %q", got)
	}
	// The retried request carries the user's message once, not a re-added copy.
	requests := h.llmClient.requestsSnapshot()
	users := 0
	for _, m := range requests[1].Messages {
		if m.Role == llm.RoleUser && m.Content == "try this" {
			users++
		}
	}
	if users != 1 {
		t.Fatalf("expected the user's message once in the retried request, got %d", users)
	}
}

func TestTurnServiceIntegrationRetryKeepsToolCallsAndDoesNotRerunThem(t *testing.T) {
	h := newTurnServiceIntegrationHarness(t, [][]llm.StreamEvent{
		{{ToolCalls: []llm.ToolCall{{ID: "call_1", Index: 0, Name: "list_memories", Arguments: "{}"}}}},
		{{TextDelta: "first answer"}},
		{{TextDelta: "retry answer"}},
	})

	err := h.runChatTurn(t, 201, llm.Message{
		Role:    llm.RoleUser,
		Content: "what do you remember?",
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := h.turnService.RegenerateAnswer(context.Background(), h.user, testDialogID, 202); err != nil {
		t.Fatal(err)
	}

	events := h.traceEvents(t, testDialogID)
	wantTypes := []string{models.EventTypeUserMsg, models.EventTypeModelMsg, models.EventTypeToolResult, models.EventTypeModelMsg}
	if len(events) != len(wantTypes) {
		t.Fatalf("expected user, tool call, tool result, new answer; got %d events", len(events))
	}
	for i, want := range wantTypes {
		if events[i].EventType != want {
			t.Fatalf("event %d: got %s want %s", i, events[i].EventType, want)
		}
	}
	if got := decodePayload[models.ModelMsgPayload](t, events[3].Payload).Content; got != "retry answer" {
		t.Fatalf("expected the regenerated answer, got %q", got)
	}
	// Three model calls in total: the tool call and the answer, then one for the retry.
	// The tool wasn't run again: its single result is reused.
	requests := h.llmClient.requestsSnapshot()
	if len(requests) != 3 {
		t.Fatalf("expected one model call for the retry, got %d calls in total", len(requests))
	}
	retried := requests[2].Messages
	if last := retried[len(retried)-1]; last.Role != llm.RoleTool || last.ToolResult == nil || last.ToolResult.CallID != "call_1" {
		t.Fatalf("expected the retry to continue from the kept tool result, got %#v", last)
	}
}

func TestTurnServiceIntegrationRunScheduledTurnNotifiesViaTool(t *testing.T) {
	h := newTurnServiceIntegrationHarness(t, [][]llm.StreamEvent{
		{
			{ToolCalls: []llm.ToolCall{{
				ID:        "call_1",
				Index:     0,
				Name:      "notify_user",
				Arguments: `{"message":"breaking news!"}`,
			}}},
		},
		{{TextDelta: "Notified the user."}},
	})

	reminder := models.Reminder{
		ID: 1, UserID: h.user.Id, DialogID: testDialogID,
		Message: "check news", ActionType: models.ReminderActionPrompt, ActionPrompt: "check for news",
	}
	result, err := h.turnService.RunScheduledTurn(context.Background(), h.user, reminder)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Notified {
		t.Fatal("expected notified=true after the model called notify_user")
	}
	if result.Message != "breaking news!" {
		t.Fatalf("message: got %q", result.Message)
	}

	events := h.traceEvents(t, testDialogID)
	var sawToolResult bool
	for _, e := range events {
		if e.EventType == models.EventTypeToolResult {
			sawToolResult = true
		}
	}
	if !sawToolResult {
		t.Fatal("expected the notify_user call to be recorded in the origin thread's trace")
	}

	// An undelivered result must be discardable, so a retry doesn't see the
	// notify_user call and conclude the news was already reported.
	if result.TraceTurn.FirstUserMsgID == 0 {
		t.Fatal("expected the run's Turn to be reported")
	}
	if err := h.traceStore.DiscardTurn(result.TraceTurn); err != nil {
		t.Fatal(err)
	}
	if left := h.traceEvents(t, testDialogID); len(left) != 0 {
		t.Fatalf("expected discarding Turn to remove the whole run from the trace, %d events left", len(left))
	}
}

func TestTurnServiceIntegrationRunScheduledTurnSkipsWhenNoToolCall(t *testing.T) {
	h := newTurnServiceIntegrationHarness(t, [][]llm.StreamEvent{
		{{TextDelta: "Nothing new since last check."}},
	})

	reminder := models.Reminder{
		ID: 1, UserID: h.user.Id, DialogID: testDialogID,
		Message: "check news", ActionType: models.ReminderActionPrompt, ActionPrompt: "check for news",
	}
	result, err := h.turnService.RunScheduledTurn(context.Background(), h.user, reminder)
	if err != nil {
		t.Fatal(err)
	}
	if result.Notified {
		t.Fatalf("expected notified=false when the model never called notify_user, got message %q", result.Message)
	}
}

// TestScheduledActionRunnerExcludesConsolidation locks in the fix for a scheduled
// check's synthetic "[Scheduled reminder action triggered]" input triggering fact/
// preference extraction as if the user had said it: the chat and scheduled-action
// Agents must run on separate Runners, and only the chat one may carry
// MemoryExtractionPlugin.
func TestScheduledActionRunnerExcludesConsolidation(t *testing.T) {
	h := newTurnServiceIntegrationHarness(t, nil)

	for _, p := range h.turnService.scheduledActionRunner.plugins {
		if _, ok := p.(*MemoryExtractionPlugin); ok {
			t.Fatal("scheduled-action runner must not run consolidation")
		}
	}

	foundOnChatRunner := false
	for _, p := range h.turnService.runner.plugins {
		if _, ok := p.(*MemoryExtractionPlugin); ok {
			foundOnChatRunner = true
		}
	}
	if !foundOnChatRunner {
		t.Fatal("expected the chat runner to still run consolidation")
	}
}

type turnServiceIntegrationHarness struct {
	db          *database.DB
	user        models.User
	userRepo    *repositories.UserRepo
	traceRepo   *repositories.TraceRepo
	traceStore  *TraceStore
	turnService *TurnService
	llmClient   *fakeLLMClient
}

func newTurnServiceIntegrationHarness(t *testing.T, streams [][]llm.StreamEvent) *turnServiceIntegrationHarness {
	t.Helper()

	db, err := database.NewDB(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Logf("close db: %v", err)
		}
	})
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}

	userRepo := repositories.NewUserRepo(db)
	traceRepo := repositories.NewTraceRepo(db)
	prefRepo := repositories.NewPreferenceRepo(db)
	factRepo := repositories.NewFactRepo(db)
	episodeRepo := repositories.NewEpisodeRepo(db)
	reminderRepo := repositories.NewReminderRepo(db)

	openaiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/responses":
			_, _ = w.Write([]byte(`{"id":"resp_test","object":"response","created_at":0,"status":"completed","model":"test","output":[{"id":"msg_test","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"{\"candidates\":[]}" }]}],"usage":{"input_tokens":1,"input_tokens_details":{"cached_tokens":0},"output_tokens":1,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":2}}`))
		case "/v1/embeddings":
			_, _ = w.Write([]byte(`{"object":"list","model":"test-embedding","data":[{"object":"embedding","index":0,"embedding":[1.0,0.0,0.0]}],"usage":{"prompt_tokens":1,"total_tokens":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(openaiServer.Close)
	openaiClient := openai.NewClient(
		option.WithAPIKey("test-token"),
		option.WithBaseURL(openaiServer.URL+"/v1"),
	)

	embedder := NewEmbedder(&openaiClient, "test-embedding")
	extractor := NewExtractor(&openaiClient, "test-extractor")
	summarizer := NewSummarizer(&openaiClient, "test-summarizer")

	traceStore := NewTraceStore(traceRepo)
	retriever := NewRetriever(traceRepo, prefRepo, factRepo, episodeRepo, embedder, RetrievalConfig{
		FactsTopK:    3,
		EpisodesTopK: 3,
	})
	consolidator := NewMemoryConsolidator(prefRepo, factRepo, embedder, extractor, ConsolidationConfig{
		FactConfidenceMin:   0.8,
		PrefConfidenceMin:   0.8,
		SemanticDedupCosine: 0.95,
	})
	episodeStore := NewEpisodeStore(traceRepo, episodeRepo, summarizer, embedder, EpisodeConfig{MinTurns: 2})
	historyPlugin := NewHistoryPlugin(traceStore, retriever)
	memoryExtractionPlugin := NewMemoryExtractionPlugin(consolidator)

	memoryService := NewMemoryService(prefRepo, consolidator, episodeStore)
	reminderTools := NewReminderTools(reminderRepo, prefRepo)
	llmClient := &fakeLLMClient{
		models:  map[string]struct{}{"test-model": {}},
		streams: streams,
	}
	turnService := NewTurnService(TurnServiceDeps{
		Client:                 llmClient,
		UsersRepo:              userRepo,
		MemoryService:          memoryService,
		Trace:                  traceStore,
		Episodes:               episodeStore,
		HistoryPlugin:          historyPlugin,
		MemoryExtractionPlugin: memoryExtractionPlugin,
		ReminderTools:          reminderTools,
		WebSearchService:       nil,
		DefaultModel:           "test-model",
	})

	user, err := userRepo.Register(12345, "Vadim", "", "vadim", 54321, true, "test-model")
	if err != nil {
		t.Fatal(err)
	}

	return &turnServiceIntegrationHarness{
		db:          db,
		user:        user,
		userRepo:    userRepo,
		traceRepo:   traceRepo,
		traceStore:  traceStore,
		turnService: turnService,
		llmClient:   llmClient,
	}
}

// runChatTurn writes msg to the trace the way the dialog worker does when it takes a
// queued message, then runs it through RunChatTurn, the entry point production uses.
func (h *turnServiceIntegrationHarness) runChatTurn(t *testing.T, tgMsgID int64, msg llm.Message) error {
	t.Helper()
	return h.runChatTurnWithContext(context.Background(), t, tgMsgID, msg)
}

func (h *turnServiceIntegrationHarness) runChatTurnWithContext(ctx context.Context, t *testing.T, tgMsgID int64, msg llm.Message) error {
	t.Helper()
	turn, err := h.traceStore.BeginTurn(h.user.Id, testDialogID, msg, tgMsgID)
	if err != nil {
		return err
	}
	input := UserInput{TraceID: turn.FirstUserMsgID, TgMessageID: tgMsgID, Message: msg}
	return h.turnService.RunChatTurn(ctx, h.user, turn, []UserInput{input}, nil)
}

// finalAnswer returns the content of the dialog's last trace event, which must be a
// model message.
func (h *turnServiceIntegrationHarness) finalAnswer(t *testing.T) string {
	t.Helper()
	events := h.traceEvents(t, testDialogID)
	last := events[len(events)-1]
	if last.EventType != models.EventTypeModelMsg {
		t.Fatalf("expected the dialog to end with a model message, got %s", last.EventType)
	}
	return decodePayload[models.ModelMsgPayload](t, last.Payload).Content
}

func (h *turnServiceIntegrationHarness) traceEvents(t *testing.T, dialogID int64) []models.TraceEvent {
	t.Helper()
	events, err := h.traceRepo.GetAllForDialog(h.user.Id, dialogID)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func decodePayload[T any](t *testing.T, payload json.RawMessage) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(payload, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

type fakeLLMClient struct {
	mu       sync.Mutex
	models   map[string]struct{}
	streams  [][]llm.StreamEvent
	requests []llm.Request
}

func (c *fakeLLMClient) IsClientRegistered(modelID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.models[modelID]
	return ok
}

// Capabilities reports full support for every registered model: none of the existing
// callers of this fake exercise capability gating, so the permissive default keeps them
// unaffected.
func (c *fakeLLMClient) Capabilities(modelID string) llm.Capabilities {
	return llm.Capabilities{FunctionTools: true, Vision: true, ToolChoice: true}
}

func (c *fakeLLMClient) Stream(ctx context.Context, request llm.Request) (llm.Stream, error) {
	// Like a real provider client, a cancelled request fails before any output.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, request)
	if len(c.streams) == 0 {
		return &fakeStream{err: io.EOF}, nil
	}
	events := c.streams[0]
	c.streams = c.streams[1:]
	return &fakeStream{events: events, err: io.EOF}, nil
}

func (c *fakeLLMClient) requestsSnapshot() []llm.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]llm.Request, len(c.requests))
	copy(out, c.requests)
	return out
}

type fakeStream struct {
	events []llm.StreamEvent
	idx    int
	err    error
}

func (s *fakeStream) Next() bool {
	if s.idx >= len(s.events) {
		return false
	}
	s.idx++
	return true
}

func (s *fakeStream) Event() llm.StreamEvent {
	return s.events[s.idx-1]
}

func (s *fakeStream) Err() error {
	return s.err
}

func (s *fakeStream) Close() error {
	return nil
}
