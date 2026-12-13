package services

import (
	"context"
	"errors"
	"testing"
	"time"

	"vadimgribanov.com/tg-gpt/internal/llm"
	"vadimgribanov.com/tg-gpt/internal/models"
	"vadimgribanov.com/tg-gpt/internal/repositories"
	"vadimgribanov.com/tg-gpt/internal/telegram_utils"
)

// dispatchedTurnService runs the real TurnService behind the real dispatcher, replying
// through a fake Telegram server.
func dispatchedTurnService(t *testing.T, streams [][]llm.StreamEvent) (*turnServiceIntegrationHarness, *DialogQueue, *fakeTelegramServer) {
	t.Helper()
	h := newTurnServiceIntegrationHarness(t, streams)
	fakeTg := newFakeTelegramServer(t)
	h.turnService.replies = telegram_utils.NewStreamerFactory(newTestBot(t, fakeTg.server.URL))
	d := NewDialogQueue(h.db, repositories.NewDialogJobRepo(h.db), h.traceStore, h.turnService, &fakeReminderHandler{}, h.userRepo)
	t.Cleanup(func() { _ = d.Stop(context.Background()) })
	return h, d, fakeTg
}

func waitDialogIdle(t *testing.T, d *DialogQueue, user models.User, dialogID int64) {
	t.Helper()
	waitUntil(t, 3*time.Second, func() bool { return !d.isActive(user.Id, dialogID) })
}

func TestDispatchedTurnAndRetryReplyToTheStoredMessage(t *testing.T) {
	h, d, fakeTg := dispatchedTurnService(t, [][]llm.StreamEvent{
		{{TextDelta: "first answer"}},
		{{TextDelta: "retry answer"}},
	})
	ctx := context.Background()

	if err := d.Submit(ctx, h.user, testDialogID, 301, llm.Message{Role: llm.RoleUser, Content: "try this"}); err != nil {
		t.Fatal(err)
	}
	waitDialogIdle(t, d, h.user, testDialogID)

	// /retry pops the exchange the queued message was written as; nothing in the queue
	// may block deleting those trace events.
	if err := d.EnqueueRetry(ctx, h.user, testDialogID, 302); err != nil {
		t.Fatal(err)
	}
	waitDialogIdle(t, d, h.user, testDialogID)

	sent, replyTos, threads := fakeTg.sentMessages(), fakeTg.sentReplyTos(), fakeTg.sentThreadIDs()
	if len(sent) != 2 || sent[0] != "first answer" || sent[1] != "retry answer" {
		t.Fatalf("expected the answer and its retry sent, got %#v", sent)
	}
	if replyTos[0] != "301" || replyTos[1] != "301" {
		t.Fatalf("expected both answers to reply to the user's message 301, got %v", replyTos)
	}
	if threads[0] != "777" || threads[1] != "777" {
		t.Fatalf("expected both answers in the dialog's thread, got %v", threads)
	}

	events := h.traceEvents(t, testDialogID)
	if len(events) != 2 {
		t.Fatalf("expected the retry to replace the exchange (2 events), got %d", len(events))
	}
	if got := decodePayload[models.ModelMsgPayload](t, events[1].Payload).Content; got != "retry answer" {
		t.Fatalf("expected the retried answer in the trace, got %q", got)
	}
}

func TestDispatchedRetryWithNothingToRetryRepliesToTheCommand(t *testing.T) {
	h, d, fakeTg := dispatchedTurnService(t, nil)

	if err := d.EnqueueRetry(context.Background(), h.user, testDialogID, 400); err != nil {
		t.Fatal(err)
	}
	waitDialogIdle(t, d, h.user, testDialogID)

	sent, replyTos := fakeTg.sentMessages(), fakeTg.sentReplyTos()
	if len(sent) != 1 || sent[0] != "No messages found" || replyTos[0] != "400" {
		t.Fatalf("expected a notice replying to the /retry command, got %#v replying to %v", sent, replyTos)
	}
}

func TestDispatchedRetryOfAnImageMessageRegeneratesTheAnswer(t *testing.T) {
	h, d, fakeTg := dispatchedTurnService(t, [][]llm.StreamEvent{
		{{TextDelta: "a cat"}},
		{{TextDelta: "a tabby cat"}},
	})
	ctx := context.Background()
	photo := llm.Message{Role: llm.RoleUser, Parts: []llm.ContentPart{
		{Type: llm.ContentPartText, Text: "what is this?"},
		{Type: llm.ContentPartImageURL, ImageURL: "data:image/jpeg;base64,AA=="},
	}}
	if err := d.Submit(ctx, h.user, testDialogID, 501, photo); err != nil {
		t.Fatal(err)
	}
	waitDialogIdle(t, d, h.user, testDialogID)

	if err := d.EnqueueRetry(ctx, h.user, testDialogID, 502); err != nil {
		t.Fatal(err)
	}
	waitDialogIdle(t, d, h.user, testDialogID)

	sent, replyTos := fakeTg.sentMessages(), fakeTg.sentReplyTos()
	if len(sent) != 2 || sent[1] != "a tabby cat" || replyTos[1] != "501" {
		t.Fatalf("expected the regenerated answer replying to the photo, got %#v replying to %v", sent, replyTos)
	}
	events := h.traceEvents(t, testDialogID)
	if len(events) != 2 || len(decodePayload[models.UserMsgPayload](t, events[0].Payload).MultiContent) != 2 {
		t.Fatalf("expected the photo message kept with its new answer, got %d events", len(events))
	}
}

func TestAFailedTurnGetsANoticeAndACancelledOneAnInterruptedNote(t *testing.T) {
	h, _, fakeTg := dispatchedTurnService(t, nil)
	streamer := h.turnService.replyStream(h.user, testDialogID, 600)
	if _, err := h.traceStore.BeginTurn(h.user.Id, testDialogID, llm.Message{Role: llm.RoleUser, Content: "question"}, 600); err != nil {
		t.Fatal(err)
	}

	// Cancelled (by /cancel or by shutdown) before an answer was saved: noted in history,
	// nothing sent to the chat.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	h.turnService.finishTurn(cancelled, h.user, testDialogID, streamer, context.Canceled)
	events := h.traceEvents(t, testDialogID)
	if len(events) != 2 || decodePayload[models.ModelMsgPayload](t, events[1].Payload).Content != interruptedNote {
		t.Fatalf("expected the interrupted note as the answer, got %d events", len(events))
	}
	if sent := fakeTg.sentMessages(); len(sent) != 0 {
		t.Fatalf("expected no notice for a cancelled turn, got %#v", sent)
	}

	// Any other failure: a notice in the chat.
	h.turnService.finishTurn(context.Background(), h.user, testDialogID, streamer, errors.New("provider down"))
	if sent := fakeTg.sentMessages(); len(sent) != 1 || sent[0] != failedAnswerNotice {
		t.Fatalf("expected the failure notice, got %#v", sent)
	}
}

func TestACancelledTurnWhoseAnswerWasSavedIsNotMarkedInterrupted(t *testing.T) {
	h, _, _ := dispatchedTurnService(t, nil)
	turn, err := h.traceStore.BeginTurn(h.user.Id, testDialogID, llm.Message{Role: llm.RoleUser, Content: "question"}, 700)
	if err != nil {
		t.Fatal(err)
	}
	// The final answer was saved; the cancel arrived while it was still being delivered.
	if _, err := h.traceStore.AppendModelMsg(turn, llm.Message{Role: llm.RoleAssistant, Content: "the full answer"}, "m", 0); err != nil {
		t.Fatal(err)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	h.turnService.finishTurn(cancelled, h.user, testDialogID, nil, context.Canceled)

	events := h.traceEvents(t, testDialogID)
	if len(events) != 2 || decodePayload[models.ModelMsgPayload](t, events[1].Payload).Content != "the full answer" {
		t.Fatalf("expected the saved answer left as the last event, got %d events", len(events))
	}
}

func TestACancelledTurnStartsNoModelCallAndIsMarkedInterrupted(t *testing.T) {
	h, _, _ := dispatchedTurnService(t, [][]llm.StreamEvent{{{TextDelta: "never sent"}}})
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	// What the worker does with a job /cancel reached while it was being claimed.
	if err := h.runChatTurnWithContext(cancelled, t, 800, llm.Message{Role: llm.RoleUser, Content: "cancelled early"}); err == nil {
		t.Fatal("expected the cancelled turn to fail")
	}

	events := h.traceEvents(t, testDialogID)
	if len(events) != 2 || decodePayload[models.ModelMsgPayload](t, events[1].Payload).Content != interruptedNote {
		t.Fatalf("expected the user's message answered by the interrupted note, got %d events", len(events))
	}
}

func TestARetryCancelledBeforeItStartsKeepsTheOldAnswer(t *testing.T) {
	h, _, _ := dispatchedTurnService(t, nil)
	turn, err := h.traceStore.BeginTurn(h.user.Id, testDialogID, llm.Message{Role: llm.RoleUser, Content: "question"}, 900)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.traceStore.AppendModelMsg(turn, llm.Message{Role: llm.RoleAssistant, Content: "old answer"}, "m", 0); err != nil {
		t.Fatal(err)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := h.turnService.RegenerateAnswer(cancelled, h.user, testDialogID, 901); err == nil {
		t.Fatal("expected the cancelled retry to stop")
	}

	events := h.traceEvents(t, testDialogID)
	if len(events) != 2 || decodePayload[models.ModelMsgPayload](t, events[1].Payload).Content != "old answer" {
		t.Fatalf("expected the old answer kept, got %d events", len(events))
	}
}
