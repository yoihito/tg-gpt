package services

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sync"

	"vadimgribanov.com/tg-gpt/internal/database"
	"vadimgribanov.com/tg-gpt/internal/llm"
	"vadimgribanov.com/tg-gpt/internal/models"
	"vadimgribanov.com/tg-gpt/internal/repositories"
	"vadimgribanov.com/tg-gpt/internal/telegram_utils"
)

// TurnDispatcher serializes access to each (user, dialog): at most one turn runs at a
// time per dialog, concurrent submissions for different dialogs proceed independently,
// bursts of messages that arrive before a turn starts are coalesced into one, and
// messages that arrive while a turn is already running are folded into it via
// Runner's mid-turn drain instead of racing it. It never executes a turn itself — all
// of that is delegated to TextService/Runner; this is purely the per-dialog scheduling
// layer above them (the same shape as one actor/grain per conversation, just scoped to
// this single process rather than a cluster).
// turnRunner is the seam TurnDispatcher schedules onto — satisfied by *TextService in
// production. Keeping it as an interface lets the per-dialog scheduling/coalescing
// logic be tested against a fake, without needing a full TextService (LLM client,
// memory subsystem, tool set, ...) just to drive concurrent Submit calls.
type turnRunner interface {
	PrepareUserForInput(ctx context.Context, user models.User) (models.User, error)
	RunAttachedTurn(
		ctx context.Context,
		user models.User,
		mctx TurnContext,
		inputs []UserInput,
		streamer *telegram_utils.TelegramStreamer,
		drainNewInputs func(context.Context) ([]UserInput, error),
	) (string, error)
}

type TurnDispatcher struct {
	db         *database.DB
	pending    *repositories.PendingInputRepo
	trace      *TraceStore
	text       turnRunner
	maxPending int

	mu     sync.Mutex
	active map[conversationKey]*activeConversation
}

type conversationKey struct {
	userID   int64
	dialogID int64
}

type activeConversation struct {
	cancel        context.CancelFunc
	pendingSignal bool
	streamers     map[int64]*telegram_utils.TelegramStreamer
	// user is the latest user snapshot from Submit, so a TryRunExclusive holder can
	// hand the dialog off to a regular run loop for messages that queued up behind it.
	user models.User
}

func NewTurnDispatcher(
	db *database.DB,
	pending *repositories.PendingInputRepo,
	trace *TraceStore,
	text turnRunner,
) *TurnDispatcher {
	return &TurnDispatcher{
		db:         db,
		pending:    pending,
		trace:      trace,
		text:       text,
		maxPending: 100,
		active:     make(map[conversationKey]*activeConversation),
	}
}

func (r *TurnDispatcher) Submit(
	ctx context.Context,
	user models.User,
	dialogID int64,
	tgMessageID int64,
	msg llm.Message,
	streamer *telegram_utils.TelegramStreamer,
) error {
	preparedUser, err := r.text.PrepareUserForInput(ctx, user)
	if err != nil {
		return err
	}
	user = preparedUser
	key := conversationKey{userID: user.Id, dialogID: dialogID}
	if _, err := r.pending.Insert(ctx, repositories.InsertPendingInput{
		UserID:      user.Id,
		DialogID:    dialogID,
		TgMessageID: tgMessageID,
		Message:     msg,
	}); err != nil {
		return err
	}

	r.mu.Lock()
	if active := r.active[key]; active != nil {
		active.pendingSignal = true
		active.user = user
		if streamer != nil {
			active.streamers[tgMessageID] = streamer
		}
		r.mu.Unlock()
		return nil
	}

	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	active := &activeConversation{
		cancel:    cancel,
		streamers: make(map[int64]*telegram_utils.TelegramStreamer),
	}
	if streamer != nil {
		active.streamers[tgMessageID] = streamer
	}
	r.active[key] = active
	r.mu.Unlock()

	go r.run(runCtx, key, user, active)
	return nil
}

// TryRunExclusive runs fn as the dialog's current turn — for work that isn't driven by
// a user message (reminders, scheduled actions) but still writes to the dialog's trace
// and so must not interleave with a running chat turn. If a turn is already active it
// returns ran=false immediately without calling fn; the caller is expected to retry
// later rather than block. Messages the user sends while fn runs queue up as pending
// inputs exactly as they would behind a chat turn, and are picked up by a regular run
// loop once fn returns. /cancel (CancelDialog) cancels fn's context.
func (r *TurnDispatcher) TryRunExclusive(ctx context.Context, user models.User, dialogID int64, fn func(context.Context) error) (ran bool, err error) {
	key := conversationKey{userID: user.Id, dialogID: dialogID}
	runCtx, cancel := context.WithCancel(ctx)

	r.mu.Lock()
	if r.active[key] != nil {
		r.mu.Unlock()
		cancel()
		return false, nil
	}
	active := &activeConversation{
		cancel:    cancel,
		streamers: make(map[int64]*telegram_utils.TelegramStreamer),
		user:      user,
	}
	r.active[key] = active
	r.mu.Unlock()

	defer func() {
		cancel()
		r.releaseExclusive(ctx, key, active)
	}()
	return true, fn(runCtx)
}

// releaseExclusive ends a TryRunExclusive hold: if user messages queued up behind it,
// the dialog is handed straight to a regular run loop (keeping the same active entry,
// so no Submit can slip in and start a second loop); otherwise the dialog is freed.
func (r *TurnDispatcher) releaseExclusive(ctx context.Context, key conversationKey, active *activeConversation) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active[key] != active {
		return
	}
	if !active.pendingSignal {
		delete(r.active, key)
		return
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	active.cancel = cancel
	go r.run(runCtx, key, active.user, active)
}

func (r *TurnDispatcher) CancelDialog(ctx context.Context, userID, dialogID int64) error {
	key := conversationKey{userID: userID, dialogID: dialogID}
	r.mu.Lock()
	if active := r.active[key]; active != nil {
		active.cancel()
	}
	r.mu.Unlock()
	return r.pending.DiscardForDialog(ctx, userID, dialogID)
}

func (r *TurnDispatcher) IsActive(userID, dialogID int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.active[conversationKey{userID: userID, dialogID: dialogID}]
	return ok
}

func (r *TurnDispatcher) run(ctx context.Context, key conversationKey, user models.User, active *activeConversation) {
	defer func() {
		r.mu.Lock()
		if r.active[key] == active {
			delete(r.active, key)
		}
		r.mu.Unlock()
	}()

	for {
		if ctx.Err() != nil {
			return
		}

		inputs, err := r.attachPendingInputs(ctx, key.userID, key.dialogID)
		if err != nil {
			slog.ErrorContext(ctx, "Failed to attach pending inputs", "error", err, "user_id", key.userID, "dialog_id", key.dialogID)
			return
		}
		if len(inputs) == 0 {
			r.mu.Lock()
			if active.pendingSignal {
				active.pendingSignal = false
				r.mu.Unlock()
				continue
			}
			if r.active[key] == active {
				delete(r.active, key)
			}
			r.mu.Unlock()
			return
		}

		mctx := TurnContext{
			UserID:      key.userID,
			DialogID:    key.dialogID,
			UserTraceID: inputs[0].TraceID,
		}
		streamer := r.takeStreamer(active, inputs)
		_, err = r.text.RunAttachedTurn(ctx, user, mctx, inputs, streamer, func(ctx context.Context) ([]UserInput, error) {
			return r.attachPendingInputs(ctx, key.userID, key.dialogID)
		})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if streamer != nil {
				if noticeErr := streamer.SendStatus("Failed to answer the message"); noticeErr != nil {
					slog.ErrorContext(ctx, "Failed to send async error notice", "error", noticeErr, "user_id", key.userID, "dialog_id", key.dialogID)
				}
			}
			slog.ErrorContext(ctx, "Failed to run conversation turn", "error", err, "user_id", key.userID, "dialog_id", key.dialogID)
			return
		}
	}
}

func (r *TurnDispatcher) takeStreamer(active *activeConversation, inputs []UserInput) *telegram_utils.TelegramStreamer {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(inputs) - 1; i >= 0; i-- {
		streamer := active.streamers[inputs[i].TgMessageID]
		if streamer != nil {
			for _, input := range inputs {
				delete(active.streamers, input.TgMessageID)
			}
			return streamer
		}
	}
	return nil
}

func (r *TurnDispatcher) attachPendingInputs(ctx context.Context, userID, dialogID int64) ([]UserInput, error) {
	var attached []UserInput
	err := r.db.WithTx(ctx, func(tx *sql.Tx) error {
		pending, err := r.pending.ListPendingForDialogTx(tx, userID, dialogID, r.maxPending)
		if err != nil {
			return err
		}
		if len(pending) == 0 {
			return nil
		}

		msgs := make([]UserMsgBatchInput, 0, len(pending))
		for _, input := range pending {
			msgs = append(msgs, UserMsgBatchInput{Message: input.Message, TgMessageID: input.TgMessageID})
		}
		traceIDs, err := r.trace.AppendUserMsgBatchTx(tx, userID, dialogID, msgs)
		if err != nil {
			return err
		}
		if len(traceIDs) != len(pending) {
			return fmt.Errorf("attached trace ids mismatch: got %d want %d", len(traceIDs), len(pending))
		}
		attached = make([]UserInput, 0, len(pending))
		for i, input := range pending {
			if err := r.pending.MarkAttachedTx(tx, input.ID, traceIDs[i]); err != nil {
				return err
			}
			attached = append(attached, UserInput{
				TraceID:     traceIDs[i],
				TgMessageID: input.TgMessageID,
				Message:     input.Message,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return attached, nil
}
