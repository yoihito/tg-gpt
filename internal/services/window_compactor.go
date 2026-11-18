package services

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"vadimgribanov.com/tg-gpt/internal/llm"
	"vadimgribanov.com/tg-gpt/internal/models"
	"vadimgribanov.com/tg-gpt/internal/repositories"
)

// WindowCompactor keeps Retriever's live trace-replay window from growing without
// bound while staying cache-friendly. The naive fix — evict the single oldest turn
// every time a new one arrives past some cap — changes the replayed prefix (and so
// busts a prefix-based provider cache, e.g. OpenAI's automatic caching) on every single
// turn once a dialog exceeds that cap. Instead, WindowCompactor waits until the window's
// real size (the provider-reported InputTokens for the turn that just ran) crosses
// HighWaterTokens, then evicts however many of the oldest turns are needed to bring the
// window's own content back down to roughly LowWaterTokens, folding what it evicted into
// a rolling summary via Summarizer rather than dropping it. Between evictions — the vast
// majority of turns — the window is pure append: the exact stable-prefix behavior a
// prefix-based cache needs.
//
// Scheduled (recurring) actions are the exception: they fire hours apart, far past any
// provider prompt-cache lifetime, so their prefix is cold every run and stability buys
// nothing. For them, CompactBeforeScheduledRun compacts inline before the run, down to a
// much smaller target, since a cold prefix makes rewriting it free.
type WindowCompactor struct {
	trace                 *repositories.TraceRepo
	summarizer            *Summarizer
	lowWaterTokens        int64
	highWaterTokens       int64
	scheduledTargetTokens int64
	scheduledMinIdle      time.Duration
}

// DefaultScheduledRunMinIdle is how long a dialog must have been quiet before a
// scheduled run compacts it. OpenAI's automatic prompt cache typically lives 5–10
// minutes of inactivity; if the user chatted in the thread more recently than this,
// their cached prefix may still be warm and rewriting it would throw that away.
const DefaultScheduledRunMinIdle = 10 * time.Minute

type WindowCompactorConfig struct {
	LowWaterTokens  int
	HighWaterTokens int
	// ScheduledRunTargetTokens is the (estimated) live-window size a scheduled run
	// compacts down to before it starts. 0 disables pre-run compaction.
	ScheduledRunTargetTokens int
	// ScheduledRunMinIdle defaults to DefaultScheduledRunMinIdle when zero.
	ScheduledRunMinIdle time.Duration
}

func NewWindowCompactor(trace *repositories.TraceRepo, summarizer *Summarizer, cfg WindowCompactorConfig) *WindowCompactor {
	minIdle := cfg.ScheduledRunMinIdle
	if minIdle == 0 {
		minIdle = DefaultScheduledRunMinIdle
	}
	return &WindowCompactor{
		trace:                 trace,
		summarizer:            summarizer,
		lowWaterTokens:        int64(cfg.LowWaterTokens),
		highWaterTokens:       int64(cfg.HighWaterTokens),
		scheduledTargetTokens: int64(cfg.ScheduledRunTargetTokens),
		scheduledMinIdle:      minIdle,
	}
}

func (w *WindowCompactor) Name() string { return "window_compactor" }

var _ Plugin = (*WindowCompactor)(nil)
var _ AfterModelCallHook = (*WindowCompactor)(nil)
var _ AfterTurnHook = (*WindowCompactor)(nil)

// AfterModelCall records the real prompt size the provider just reported, so AfterTurn
// has it once the turn (and all its iterations) are done. Later iterations overwrite
// earlier ones on purpose: by the time the turn ends, this holds the size of the request
// that produced the final response — the most representative measurement of how big
// this dialog's context currently is. usage.InputTokens == 0 means this iteration never
// reached the provider (Runner's iteration-cap/vision-unsupported abort path finalizes
// with a zero-value Usage) — ignored rather than overwriting a real prior measurement
// with it, since the abort path fires only after real iterations already ran and is
// exactly when the context is largest, the last turn compaction should skip.
func (w *WindowCompactor) AfterModelCall(ctx context.Context, rc *RunContext, content string, toolCalls []llm.ToolCall, usage llm.Usage) error {
	if usage.InputTokens > 0 {
		rc.LastInputTokens = usage.InputTokens
	}
	return nil
}

// AfterTurn fires compaction in the background — it only affects what the *next* turn
// in this dialog replays, never the response just produced, so it never adds latency to
// the turn the user is waiting on.
func (w *WindowCompactor) AfterTurn(ctx context.Context, rc *RunContext, finalResponse string) {
	go w.MaybeCompact(context.WithoutCancel(ctx), rc.TurnCtx.UserID, rc.TurnCtx.DialogID, rc.LastInputTokens)
}

// MaybeCompact evicts the oldest turns from the live window — enough to bring the
// window's own (estimated) size back down to roughly LowWaterTokens, always keeping at
// least the most recent turn — once currentInputTokens (the real size of the turn that
// just ran) exceeds HighWaterTokens; otherwise it's a no-op. Errors are logged and
// swallowed — a stale/missing compaction state just means the next turn replays a bit
// more history than ideal, never something worth failing a turn over.
func (w *WindowCompactor) MaybeCompact(ctx context.Context, userID, dialogID, currentInputTokens int64) {
	if w.highWaterTokens <= 0 || currentInputTokens <= w.highWaterTokens {
		return
	}
	if err := w.compact(ctx, userID, dialogID, compactOptions{
		targetTokens:   w.lowWaterTokens,
		keepLatestTurn: true,
		reason:         "high_water",
	}); err != nil {
		slog.WarnContext(ctx, "WindowCompactor: compaction failed", "error", err, "user_id", userID, "dialog_id", dialogID)
	}
}

// CompactBeforeScheduledRun shrinks the live window to ScheduledRunTargetTokens right
// before a scheduled action runs. Because the scheduled run's prompt cache is cold
// anyway, rewriting the prefix costs nothing, while every token left in the window is
// paid uncached on the run's first model call. Unlike MaybeCompact it may evict every
// turn — what earlier checks found and reported survives in the rolling summary (see
// renderToolCall). Skipped when the dialog saw activity within ScheduledRunMinIdle, so
// a user mid-conversation in the thread keeps their warm cache. Synchronous: nobody is
// waiting on a scheduled run's latency, and the run must see the compacted window.
func (w *WindowCompactor) CompactBeforeScheduledRun(ctx context.Context, userID, dialogID int64, now time.Time) error {
	if w.scheduledTargetTokens <= 0 {
		return nil
	}
	return w.compact(ctx, userID, dialogID, compactOptions{
		targetTokens: w.scheduledTargetTokens,
		minIdle:      w.scheduledMinIdle,
		now:          now,
		reason:       "scheduled_run",
	})
}

type compactOptions struct {
	// targetTokens is the estimated live-window size to evict down to.
	targetTokens int64
	// keepLatestTurn forbids evicting the most recent turn even if it alone exceeds
	// targetTokens.
	keepLatestTurn bool
	// minIdle, when > 0, skips compaction if the dialog's newest event is younger than
	// this relative to now.
	minIdle time.Duration
	now     time.Time
	reason  string
}

func (w *WindowCompactor) compact(ctx context.Context, userID, dialogID int64, opts compactOptions) error {
	windowStart, prevSummary, err := w.trace.GetCompactionState(userID, dialogID)
	if err != nil {
		return fmt.Errorf("read compaction state: %w", err)
	}

	events, err := w.trace.GetEventsFrom(userID, dialogID, windowStart)
	if err != nil {
		return fmt.Errorf("read window events: %w", err)
	}
	if len(events) == 0 {
		return nil
	}
	if opts.minIdle > 0 {
		lastActivity := time.Unix(events[len(events)-1].CreatedAt, 0)
		if opts.now.Sub(lastActivity) < opts.minIdle {
			return nil
		}
	}

	groups, startIdx := groupEventsByTurn(events)
	keep := 0
	if opts.keepLatestTurn {
		keep = 1
	}
	if len(groups) <= keep {
		return nil
	}

	var total int64
	for _, g := range groups {
		total += g.tokens
	}
	if total <= opts.targetTokens {
		// The window's own content is already small — whatever made the prompt big
		// lives elsewhere (system prompt, preferences, rolling summary), and evicting
		// more live turns wouldn't help.
		return nil
	}

	remaining := total
	boundary := 0
	for boundary < len(groups)-keep && remaining > opts.targetTokens {
		remaining -= groups[boundary].tokens
		boundary++
	}

	var newWindowStart int64
	var evicted []models.TraceEvent
	if boundary == len(groups) {
		// Everything goes; the next appended event (turn_index MAX+1) opens the window.
		newWindowStart = events[len(events)-1].TurnIndex + 1
		evicted = events
	} else {
		newWindowStart = groups[boundary].turnIndex
		evicted = events[:startIdx[boundary]]
	}
	if len(evicted) == 0 {
		return nil
	}

	newSummary, err := w.summarizer.Compact(ctx, prevSummary, evicted)
	if err != nil {
		return fmt.Errorf("compaction summary: %w", err)
	}

	applied, err := w.trace.AdvanceCompaction(userID, dialogID, windowStart, newWindowStart, newSummary)
	if err != nil {
		return err
	}
	if !applied {
		slog.InfoContext(ctx, "Dialog window compaction discarded: window advanced concurrently",
			"user_id", userID, "dialog_id", dialogID, "reason", opts.reason)
		return nil
	}
	slog.InfoContext(ctx, "Dialog window compacted",
		"user_id", userID, "dialog_id", dialogID, "reason", opts.reason,
		"evicted_turns", boundary, "evicted_tokens_est", total-remaining, "new_window_start", newWindowStart,
	)
	return nil
}

type turnGroup struct {
	turnIndex int64
	tokens    int64
}

// groupEventsByTurn splits events (already ordered oldest-first) into per-turn groups,
// each starting at a user_msg event, alongside each group's start index into events —
// so the caller can slice events directly instead of issuing a second query.
func groupEventsByTurn(events []models.TraceEvent) ([]turnGroup, []int) {
	var groups []turnGroup
	var startIdx []int
	for i, e := range events {
		if e.EventType == models.EventTypeUserMsg {
			groups = append(groups, turnGroup{turnIndex: e.TurnIndex})
			startIdx = append(startIdx, i)
		}
		if len(groups) == 0 {
			// Defensive only: the window always starts at a user_msg in practice.
			continue
		}
		groups[len(groups)-1].tokens += eventEstimatedTokens(e)
	}
	return groups, startIdx
}

// estimateTokens is a rough token-count heuristic (~4 characters per token for English
// text — OpenAI's own commonly cited rule of thumb) used only to decide how many of the
// oldest turns to evict once compaction is triggered. It never drives the trigger itself
// (that's the provider-reported InputTokens in MaybeCompact) and isn't used for billing,
// so a real tokenizer dependency isn't worth adding here.
func estimateTokens(s string) int64 {
	if s == "" {
		return 0
	}
	return int64((len(s) + 3) / 4)
}

// imageTokenEstimate is a flat per-image stand-in: an image URL's length says nothing
// about the image's actual token cost, so pick a representative constant instead of
// measuring the wrong thing precisely.
const imageTokenEstimate = int64(300)

func eventEstimatedTokens(e models.TraceEvent) int64 {
	switch e.EventType {
	case models.EventTypeUserMsg:
		var p models.UserMsgPayload
		if json.Unmarshal(e.Payload, &p) != nil {
			return 0
		}
		total := estimateTokens(p.Content)
		for _, part := range p.MultiContent {
			switch part.Type {
			case llm.ContentPartText:
				total += estimateTokens(part.Text)
			case llm.ContentPartImageURL:
				total += imageTokenEstimate
			}
		}
		return total
	case models.EventTypeModelMsg:
		var p models.ModelMsgPayload
		if json.Unmarshal(e.Payload, &p) != nil {
			return 0
		}
		total := estimateTokens(p.Content)
		for _, tc := range p.ToolCalls {
			total += estimateTokens(tc.Name) + estimateTokens(tc.Arguments)
		}
		return total
	case models.EventTypeToolResult:
		var p models.ToolResultPayload
		if json.Unmarshal(e.Payload, &p) != nil {
			return 0
		}
		return estimateTokens(p.Result)
	default:
		return 0
	}
}
