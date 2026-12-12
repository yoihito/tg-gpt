package services

import (
	"database/sql"
	"encoding/json"
	"fmt"

	"vadimgribanov.com/tg-gpt/internal/llm"
	"vadimgribanov.com/tg-gpt/internal/models"
	"vadimgribanov.com/tg-gpt/internal/repositories"
)

// TraceStore is the per-turn conversation journal: it appends user/model/tool events to
// the trace and lets a turn be popped back off for retry. It owns no retrieval or
// consolidation logic — see Retriever and MemoryConsolidator for those.
type TraceStore struct {
	trace *repositories.TraceRepo
}

func NewTraceStore(trace *repositories.TraceRepo) *TraceStore {
	return &TraceStore{trace: trace}
}

type TurnContext struct {
	UserID      int64
	DialogID    int64
	UserTraceID int64
}

// BeginTurn writes the user_msg trace event and returns a TurnContext that subsequent
// calls thread through. The returned UserTraceID is the source_trace_id for any
// candidates promoted from this turn.
func (t *TraceStore) BeginTurn(
	userID, dialogID int64,
	msg llm.Message,
	tgMsgID int64,
) (TurnContext, error) {
	payload := models.UserMsgPayload{
		Content:      msg.Content,
		MultiContent: msg.Parts,
	}
	var tgPtr *int64
	if tgMsgID != 0 {
		tgPtr = &tgMsgID
	}
	id, err := t.trace.Append(repositories.AppendEventInput{
		UserID:      userID,
		DialogID:    dialogID,
		EventType:   models.EventTypeUserMsg,
		Payload:     payload,
		TgMessageID: tgPtr,
	})
	if err != nil {
		return TurnContext{}, fmt.Errorf("append user_msg: %w", err)
	}
	return TurnContext{UserID: userID, DialogID: dialogID, UserTraceID: id}, nil
}

// UserMsgBatchInput is one message to attach as a user_msg trace event via
// AppendUserMsgBatchTx.
type UserMsgBatchInput struct {
	Message     llm.Message
	TgMessageID int64
}

// AppendUserMsgBatchTx appends a batch of user_msg trace events within tx, using the same
// event shape BeginTurn uses for a single message. TurnDispatcher uses this to attach a
// burst of coalesced messages atomically alongside DialogEventRepo's own tx-scoped writes,
// so there's one place that knows how a user_msg trace event is shaped, not two.
func (t *TraceStore) AppendUserMsgBatchTx(
	tx *sql.Tx,
	userID, dialogID int64,
	msgs []UserMsgBatchInput,
) ([]int64, error) {
	events := make([]repositories.AppendEventInput, 0, len(msgs))
	for _, m := range msgs {
		var tgPtr *int64
		if m.TgMessageID != 0 {
			id := m.TgMessageID
			tgPtr = &id
		}
		events = append(events, repositories.AppendEventInput{
			EventType:   models.EventTypeUserMsg,
			Payload:     models.UserMsgPayload{Content: m.Message.Content, MultiContent: m.Message.Parts},
			TgMessageID: tgPtr,
		})
	}
	return t.trace.AppendBatchTx(tx, userID, dialogID, events)
}

// PopForRetry removes the dialog's latest exchange (its user_msg and everything after
// it) and returns the user message so it can be replayed. Returns
// repositories.ErrNoUserMessage if the dialog has no user message.
func (t *TraceStore) PopForRetry(userID, dialogID int64) (llm.Message, int64, error) {
	e, err := t.trace.PopLatestExchange(userID, dialogID)
	if err != nil {
		return llm.Message{}, 0, err
	}
	return userMsgFromEvent(e)
}

// LatestUserMessage returns the dialog's most recent user message without removing it,
// so /retry can check it can be retried before popping it.
func (t *TraceStore) LatestUserMessage(userID, dialogID int64) (llm.Message, error) {
	e, err := t.trace.LatestUserMsg(userID, dialogID)
	if err != nil {
		return llm.Message{}, err
	}
	msg, _, err := userMsgFromEvent(e)
	return msg, err
}

func userMsgFromEvent(e models.TraceEvent) (llm.Message, int64, error) {
	var p models.UserMsgPayload
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		return llm.Message{}, 0, fmt.Errorf("parse user_msg payload: %w", err)
	}
	var tgMsgID int64
	if e.TgMessageID != nil {
		tgMsgID = *e.TgMessageID
	}
	msg := llm.Message{Role: llm.RoleUser}
	if len(p.MultiContent) > 0 {
		msg.Parts = p.MultiContent
	} else {
		msg.Content = p.Content
	}
	return msg, tgMsgID, nil
}

// DiscardTurn deletes the turn mctx began (its user_msg and everything after it). Only
// safe from inside the dialog's current unit of work (see TurnDispatcher) — otherwise
// it could also delete another turn's events appended after this one began.
func (t *TraceStore) DiscardTurn(mctx TurnContext) error {
	if mctx.UserTraceID == 0 {
		return nil
	}
	return t.trace.DeleteFromEvent(mctx.UserID, mctx.DialogID, mctx.UserTraceID)
}

// AppendModelMsg records the assistant's response (with any tool calls) as a model_msg event.
func (t *TraceStore) AppendModelMsg(
	mctx TurnContext,
	content string,
	toolCalls []llm.ToolCall,
	model string,
	tgMsgID int64,
) (int64, error) {
	payload := models.ModelMsgPayload{
		Content:   content,
		ToolCalls: toolCalls,
	}
	var tgPtr *int64
	if tgMsgID != 0 {
		tgPtr = &tgMsgID
	}
	return t.trace.Append(repositories.AppendEventInput{
		UserID:      mctx.UserID,
		DialogID:    mctx.DialogID,
		EventType:   models.EventTypeModelMsg,
		Payload:     payload,
		TgMessageID: tgPtr,
		Model:       model,
	})
}

// AppendToolResult records a tool's response.
func (t *TraceStore) AppendToolResult(
	mctx TurnContext,
	toolCallID, name, result string,
) (int64, error) {
	payload := models.ToolResultPayload{
		ToolCallID: toolCallID,
		Name:       name,
		Result:     result,
	}
	return t.trace.Append(repositories.AppendEventInput{
		UserID:    mctx.UserID,
		DialogID:  mctx.DialogID,
		EventType: models.EventTypeToolResult,
		Payload:   payload,
	})
}

// IsFirstTurn reports whether the dialog's entire user_msg history consists of exactly
// attachedCount messages — i.e. whether the batch just attached (TurnDispatcher attaches
// before calling RunQueuedTurn) is the dialog's very first turn. Safe without extra
// locking: TurnDispatcher serializes all writes for a given (user, dialog) through its
// own per-dialog goroutine, so nothing else can append more user_msg events for this
// dialog between attach and this check.
func (t *TraceStore) IsFirstTurn(userID, dialogID int64, attachedCount int) (bool, error) {
	total, err := t.trace.CountUserTurns(userID, dialogID, 0)
	if err != nil {
		return false, err
	}
	return total == int64(attachedCount), nil
}

// RecordReminderFire records a fired reminder as a synthetic user/model exchange in
// the trace so subsequent conversation has context that the reminder went off.
func (t *TraceStore) RecordReminderFire(
	userID, dialogID int64,
	userText, assistantText string,
	tgAssistantMsgID int64,
) error {
	_, err := t.trace.Append(repositories.AppendEventInput{
		UserID:    userID,
		DialogID:  dialogID,
		EventType: models.EventTypeUserMsg,
		Payload:   models.UserMsgPayload{Content: userText},
	})
	if err != nil {
		return err
	}
	var tgPtr *int64
	if tgAssistantMsgID != 0 {
		tgPtr = &tgAssistantMsgID
	}
	_, err = t.trace.Append(repositories.AppendEventInput{
		UserID:      userID,
		DialogID:    dialogID,
		EventType:   models.EventTypeModelMsg,
		Payload:     models.ModelMsgPayload{Content: assistantText},
		TgMessageID: tgPtr,
	})
	return err
}
