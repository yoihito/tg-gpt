package services

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"vadimgribanov.com/tg-gpt/internal/database"
	"vadimgribanov.com/tg-gpt/internal/llm"
	"vadimgribanov.com/tg-gpt/internal/models"
	"vadimgribanov.com/tg-gpt/internal/repositories"
	"vadimgribanov.com/tg-gpt/pkg/logging"
)

// TurnDispatcher runs one actor per (user, dialog) over that dialog's event queue
// (dialog_events). Producers — Telegram handlers, /retry, the reminder scheduler — only
// enqueue; the actor takes one unit of work at a time, in queue order, and hands it to
// the handler for its kind:
//
//	for {
//	    work := next()        // wait for event
//	    if work == nil { exit }
//	    handle(work)          // build context → Runner → emit → after-turn plugins
//	}
//
// Units never mix kinds: pending messages coalesce into one chat turn, while a reminder
// or a retry runs on its own. Messages that arrive during a chat turn are folded into it
// via Runner's mid-turn drain; messages that arrive during a reminder run wait for the
// next unit. Everything that writes a dialog's trace goes through its actor, so turns
// never interleave. Besides scheduling, the dispatcher writes the user's queued messages
// to the trace when it takes them, and marks a turn the user cancelled.
type TurnDispatcher struct {
	db         *database.DB
	events     *repositories.DialogEventRepo
	trace      *TraceStore
	chat       chatHandler
	reminders  reminderEventHandler
	users      userLoader
	maxPending int

	// rootCtx is cancelled to abort work in progress; stopping is closed first, so
	// actors stop taking new units and exit once their current unit is done.
	rootCtx  context.Context
	abortAll context.CancelFunc
	stopping chan struct{}
	wg       sync.WaitGroup

	mu      sync.Mutex
	stopped bool
	active  map[conversationKey]*activeConversation
}

// chatHandler runs chat units — satisfied by *TextService.
type chatHandler interface {
	RunQueuedTurn(ctx context.Context, user models.User, mctx TurnContext, inputs []UserInput, drainNewInputs func(context.Context) ([]UserInput, error)) error
	Retry(ctx context.Context, user models.User, dialogID, commandMsgID int64) error
}

// reminderEventHandler runs reminder units — satisfied by *ReminderFirer, which also
// owns the payload format.
type reminderEventHandler interface {
	HandleReminderEvent(ctx context.Context, user models.User, payload json.RawMessage) error
}

type userLoader interface {
	GetUser(userID int64) (models.User, error)
}

// staleEventAge bounds which queued messages and retries Start still runs after a
// restart; older ones are discarded rather than answered out of the blue.
const staleEventAge = 6 * time.Hour

// interruptedNote is recorded as the answer to a chat turn the user cancelled, so later
// turns see that the request was interrupted on purpose rather than left unanswered.
const interruptedNote = "[Interrupted by the user before this answer was finished. Any tool it had started may have partially run.]"

// ErrDialogBusy is returned by EnqueueRetry while the dialog is working.
var ErrDialogBusy = errors.New("dialog is busy")

type conversationKey struct {
	userID   int64
	dialogID int64
}

type activeConversation struct {
	// user is the latest user snapshot from an enqueue, used for the next unit.
	user models.User
	// pendingSignal is set when an event is enqueued while the actor is running, so an
	// actor that just found the queue empty re-checks instead of exiting.
	pendingSignal bool
	// taking is set while the actor takes its next unit out of the queue, and
	// cancelUnit while a unit runs; /cancel acts on whichever is in progress.
	taking     bool
	cancelUnit context.CancelFunc
	unitKind   string
	// cancelled records that /cancel reached the unit being taken or run.
	cancelled bool
}

type dialogWork struct {
	kind   string
	inputs []UserInput              // message units
	event  repositories.DialogEvent // reminder and retry units
}

func NewTurnDispatcher(
	db *database.DB,
	events *repositories.DialogEventRepo,
	trace *TraceStore,
	chat chatHandler,
	reminders reminderEventHandler,
	users userLoader,
) *TurnDispatcher {
	rootCtx, abortAll := context.WithCancel(context.Background())
	return &TurnDispatcher{
		db:         db,
		events:     events,
		trace:      trace,
		chat:       chat,
		reminders:  reminders,
		users:      users,
		maxPending: 100,
		rootCtx:    rootCtx,
		abortAll:   abortAll,
		stopping:   make(chan struct{}),
		active:     make(map[conversationKey]*activeConversation),
	}
}

// Start resumes every dialog that still has queued events (e.g. after a restart).
// Queued messages and retries older than staleEventAge are discarded first.
func (d *TurnDispatcher) Start(ctx context.Context) error {
	discarded, err := d.events.DiscardStaleUserEvents(ctx, time.Now().Add(-staleEventAge))
	if err != nil {
		return err
	}
	if discarded > 0 {
		slog.InfoContext(ctx, "Discarded stale queued messages and retries", "count", discarded)
	}
	refs, err := d.events.ListDialogsWithPending(ctx)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		user, err := d.users.GetUser(ref.UserID)
		if err != nil {
			slog.ErrorContext(ctx, "Failed to load user for queued dialog", "error", err, "user_id", ref.UserID, "dialog_id", ref.DialogID)
			continue
		}
		d.signal(conversationKey{userID: ref.UserID, dialogID: ref.DialogID}, user)
	}
	if len(refs) > 0 {
		slog.InfoContext(ctx, "Resumed dialogs with queued events", "count", len(refs))
	}
	return nil
}

// Stop lets the units in progress finish, without starting new ones, until ctx ends;
// then it cancels whatever is still running and waits for it to exit. Queued events,
// including ones enqueued after Stop, stay queued for the next Start.
func (d *TurnDispatcher) Stop(ctx context.Context) error {
	d.mu.Lock()
	if !d.stopped {
		d.stopped = true
		close(d.stopping)
	}
	d.mu.Unlock()

	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		d.abortAll()
		return nil
	case <-ctx.Done():
		d.abortAll()
		<-done
		return ctx.Err()
	}
}

// Submit queues a chat message. Bursts of messages coalesce into one turn, which
// replies to the latest of them.
func (d *TurnDispatcher) Submit(ctx context.Context, user models.User, dialogID, tgMessageID int64, msg llm.Message) error {
	return d.Enqueue(ctx, user, repositories.NewDialogEvent{
		UserID:      user.Id,
		DialogID:    dialogID,
		Kind:        repositories.DialogEventKindMessage,
		Payload:     msg,
		TgMessageID: tgMessageID,
	})
}

// EnqueueRetry queues a /retry of the dialog's last exchange. While the dialog is
// working it returns ErrDialogBusy instead: the answer the user would retry isn't
// finished yet.
func (d *TurnDispatcher) EnqueueRetry(ctx context.Context, user models.User, dialogID, commandMsgID int64) error {
	if d.isActive(user.Id, dialogID) {
		return ErrDialogBusy
	}
	return d.Enqueue(ctx, user, repositories.NewDialogEvent{
		UserID:      user.Id,
		DialogID:    dialogID,
		Kind:        repositories.DialogEventKindRetry,
		Payload:     struct{}{},
		TgMessageID: commandMsgID,
	})
}

// Enqueue persists an event and wakes the dialog's actor, starting it if idle. A
// duplicate event (see DialogEventRepo.Insert) is not stored again, but still wakes the
// actor, so an event left pending without a running actor gets picked up. After Stop
// the event is still stored (Telegram has already acknowledged the update), and the
// next Start runs it.
func (d *TurnDispatcher) Enqueue(ctx context.Context, user models.User, ev repositories.NewDialogEvent) error {
	inserted, err := d.events.Insert(ctx, ev)
	if err != nil {
		return err
	}
	if !inserted {
		slog.InfoContext(ctx, "Telegram message already queued; ignoring the duplicate",
			"user_id", ev.UserID, "dialog_id", ev.DialogID, "tg_message_id", ev.TgMessageID)
	}
	d.signal(conversationKey{userID: ev.UserID, dialogID: ev.DialogID}, user)
	return nil
}

// CancelDialog cancels what the user has asked for so far in the dialog: queued
// messages and retries are discarded, and the chat or retry unit being taken or run is
// cancelled. A cancelled chat turn stays in history, marked as interrupted. Reminders,
// queued or running, are left alone: a cancelled one would only release its claim and
// fire again on the next scheduler tick.
func (d *TurnDispatcher) CancelDialog(ctx context.Context, userID, dialogID int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	// Under the lock, so the actor can't finish taking a unit between the discard and
	// the flag below.
	err := d.events.DiscardPendingUserRequests(ctx, userID, dialogID)
	if a := d.active[conversationKey{userID: userID, dialogID: dialogID}]; a != nil {
		switch {
		case a.taking:
			a.cancelled = true
		case a.cancelUnit != nil && a.unitKind != repositories.DialogEventKindReminder:
			a.cancelled = true
			a.cancelUnit()
		}
	}
	return err
}

func (d *TurnDispatcher) signal(key conversationKey, user models.User) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return
	}
	if a := d.active[key]; a != nil {
		a.pendingSignal = true
		a.user = user
		return
	}
	a := &activeConversation{user: user}
	d.active[key] = a
	d.wg.Add(1)
	go d.run(key, a)
}

// run is the dialog's actor. It exits when the queue is empty, when the dispatcher
// stops, or when it can't read the queue; the next enqueue starts a new one.
func (d *TurnDispatcher) run(key conversationKey, a *activeConversation) {
	defer d.wg.Done()
	for {
		d.mu.Lock()
		select {
		case <-d.stopping:
			d.exitLocked(key, a)
			d.mu.Unlock()
			return
		default:
		}
		a.taking = true
		a.cancelled = false
		a.pendingSignal = false
		d.mu.Unlock()

		work, err := d.next(d.rootCtx, key)

		d.mu.Lock()
		a.taking = false
		if err != nil {
			if d.rootCtx.Err() == nil {
				slog.Error("Failed to take next dialog event", "error", err, "user_id", key.userID, "dialog_id", key.dialogID)
			}
			d.exitLocked(key, a)
			d.mu.Unlock()
			return
		}
		if work == nil {
			if a.pendingSignal {
				d.mu.Unlock()
				continue
			}
			// Deciding to exit and leaving d.active happen under one lock, so an
			// enqueue either sees this actor and sets pendingSignal before we look, or
			// finds no actor and starts a new one.
			d.exitLocked(key, a)
			d.mu.Unlock()
			return
		}
		d.mu.Unlock()
		d.handle(key, a, work)
	}
}

func (d *TurnDispatcher) exitLocked(key conversationKey, a *activeConversation) {
	if d.active[key] == a {
		delete(d.active, key)
	}
}

// next claims the next unit of work in one transaction: the oldest pending event, plus
// the messages queued with it if it is a message. Nil means the queue is empty.
func (d *TurnDispatcher) next(ctx context.Context, key conversationKey) (*dialogWork, error) {
	var work *dialogWork
	err := d.db.WithTx(ctx, func(tx *sql.Tx) error {
		for {
			oldest, err := d.events.OldestPendingTx(tx, key.userID, key.dialogID)
			if err != nil || oldest == nil {
				return err
			}
			if oldest.Kind != repositories.DialogEventKindMessage {
				if err := d.events.MarkAttachedTx(tx, oldest.ID); err != nil {
					return err
				}
				work = &dialogWork{kind: oldest.Kind, event: *oldest}
				return nil
			}
			inputs, err := d.attachMessagesTx(tx, key)
			if err != nil {
				return err
			}
			if len(inputs) > 0 {
				work = &dialogWork{kind: oldest.Kind, inputs: inputs}
				return nil
			}
			// Every pending message was unreadable and got discarded; look again.
		}
	})
	if err != nil {
		return nil, err
	}
	return work, nil
}

// attachMessagesTx writes the dialog's pending messages (those queued before any other
// pending event) to the trace as user_msg events and marks them attached. A message
// whose payload can't be read is discarded rather than blocking the queue.
func (d *TurnDispatcher) attachMessagesTx(tx *sql.Tx, key conversationKey) ([]UserInput, error) {
	pending, err := d.events.ListPendingMessagesTx(tx, key.userID, key.dialogID, d.maxPending)
	if err != nil || len(pending) == 0 {
		return nil, err
	}
	msgs := make([]UserMsgBatchInput, 0, len(pending))
	inputs := make([]UserInput, 0, len(pending))
	for _, ev := range pending {
		msg, err := ev.Message()
		if err != nil {
			slog.Error("Discarding unreadable queued message", "error", err, "event_id", ev.ID)
			if err := d.events.MarkDiscardedTx(tx, ev.ID); err != nil {
				return nil, err
			}
			continue
		}
		if err := d.events.MarkAttachedTx(tx, ev.ID); err != nil {
			return nil, err
		}
		var tgMsgID int64
		if ev.TgMessageID != nil {
			tgMsgID = *ev.TgMessageID
		}
		msgs = append(msgs, UserMsgBatchInput{Message: msg, TgMessageID: tgMsgID})
		inputs = append(inputs, UserInput{TgMessageID: tgMsgID, Message: msg})
	}
	if len(inputs) == 0 {
		return nil, nil
	}
	traceIDs, err := d.trace.AppendUserMsgBatchTx(tx, key.userID, key.dialogID, msgs)
	if err != nil {
		return nil, err
	}
	if len(traceIDs) != len(inputs) {
		return nil, fmt.Errorf("attached trace ids mismatch: got %d want %d", len(traceIDs), len(inputs))
	}
	for i := range inputs {
		inputs[i].TraceID = traceIDs[i]
	}
	return inputs, nil
}

// handle runs one unit of work under its own context, which CancelDialog cancels.
func (d *TurnDispatcher) handle(key conversationKey, a *activeConversation, work *dialogWork) {
	ctx, cancel := context.WithCancel(logging.WithDialogUnit(d.rootCtx, key.userID, key.dialogID, work.event.ID))
	defer cancel()

	d.mu.Lock()
	if a.cancelled && work.kind != repositories.DialogEventKindReminder {
		// /cancel arrived while the actor was taking this unit, after the discard could
		// still reach it.
		d.mu.Unlock()
		slog.InfoContext(ctx, "Dropping unit cancelled before it started", "kind", work.kind)
		if work.kind == repositories.DialogEventKindMessage {
			d.markInterrupted(ctx, key, work.inputs)
		}
		return
	}
	a.cancelled = false
	a.cancelUnit = cancel
	a.unitKind = work.kind
	user := a.user
	d.mu.Unlock()

	var err error
	switch work.kind {
	case repositories.DialogEventKindMessage:
		err = d.handleChat(ctx, key, user, work.inputs)
	case repositories.DialogEventKindReminder:
		err = d.reminders.HandleReminderEvent(ctx, user, work.event.Payload)
	case repositories.DialogEventKindRetry:
		var cmdMsgID int64
		if work.event.TgMessageID != nil {
			cmdMsgID = *work.event.TgMessageID
		}
		err = d.chat.Retry(ctx, user, key.dialogID, cmdMsgID)
	default:
		err = fmt.Errorf("unknown dialog event kind %q", work.kind)
	}

	d.mu.Lock()
	cancelled := a.cancelled
	a.cancelUnit = nil
	a.unitKind = ""
	a.cancelled = false
	d.mu.Unlock()

	if cancelled && work.kind == repositories.DialogEventKindMessage {
		d.markInterrupted(ctx, key, work.inputs)
	}
	if err != nil && ctx.Err() == nil {
		slog.ErrorContext(ctx, "Dialog unit failed", "error", err, "kind", work.kind)
	}
}

func (d *TurnDispatcher) handleChat(ctx context.Context, key conversationKey, user models.User, inputs []UserInput) error {
	mctx := TurnContext{UserID: key.userID, DialogID: key.dialogID, UserTraceID: inputs[0].TraceID}
	drain := func(ctx context.Context) ([]UserInput, error) {
		var drained []UserInput
		err := d.db.WithTx(ctx, func(tx *sql.Tx) error {
			var err error
			drained, err = d.attachMessagesTx(tx, key)
			return err
		})
		return drained, err
	}
	return d.chat.RunQueuedTurn(ctx, user, mctx, inputs, drain)
}

// markInterrupted records interruptedNote as the answer to a cancelled chat turn. The
// user's messages stay in history, as coding agents keep them after an interrupt; a
// tool call left without a result is paired with a stand-in on replay.
func (d *TurnDispatcher) markInterrupted(ctx context.Context, key conversationKey, inputs []UserInput) {
	mctx := TurnContext{UserID: key.userID, DialogID: key.dialogID, UserTraceID: inputs[0].TraceID}
	if _, err := d.trace.AppendModelMsg(mctx, interruptedNote, nil, "", 0); err != nil {
		slog.ErrorContext(ctx, "Failed to record the interrupted turn", "error", err)
	}
}

// isActive reports whether the dialog's actor is running.
func (d *TurnDispatcher) isActive(userID, dialogID int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.active[conversationKey{userID: userID, dialogID: dialogID}]
	return ok
}
