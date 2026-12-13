package services

import (
	"context"
	"fmt"

	"vadimgribanov.com/tg-gpt/internal/llm"
	"vadimgribanov.com/tg-gpt/internal/models"
)

// Plugin is cross-cutting behavior attached to a Runner at construction time (not to a
// Definition) — it observes/mutates a turn through whichever optional hook interfaces
// below it implements. A Plugin should be stateless with respect to any single turn,
// deriving everything it needs from the RunContext passed to each hook.
type Plugin interface {
	Name() string
}

// BeforeTurnHook runs once, before the first model call, with rc.History already seeded
// with a default [system prompt, current inputs] history. A plugin can replace rc.History
// entirely (e.g. MemoryPlugin builds a richer history from retrieved memory + past trace).
type BeforeTurnHook interface {
	BeforeTurn(ctx context.Context, rc *RunContext) error
}

// BeforeModelCallHook runs once per iteration, immediately before the model is called.
type BeforeModelCallHook interface {
	BeforeModelCall(ctx context.Context, rc *RunContext) error
}

// AfterModelCallHook runs once per iteration, after the provider stream has fully
// drained, with the assistant message it produced. msg.ToolCalls is empty on the turn's
// final (no-tool-call) iteration, including the synthetic iteration produced when the
// iteration cap is hit.
type AfterModelCallHook interface {
	AfterModelCall(ctx context.Context, rc *RunContext, msg llm.Message, usage llm.Usage) error
}

// BeforeToolCallHook runs once per tool call, before it executes.
type BeforeToolCallHook interface {
	BeforeToolCall(ctx context.Context, rc *RunContext, call llm.ToolCall) error
}

// AfterToolCallHook runs once per tool call, after it executes. toolErr mirrors
// ToolSet.Execute's return: non-nil only for failures that made result meaningless.
type AfterToolCallHook interface {
	AfterToolCall(ctx context.Context, rc *RunContext, call llm.ToolCall, result string, toolErr error) error
}

// AfterTurnHook runs once, after the turn's final response is ready. It cannot abort
// the turn (the response is already decided) so it has no error return; a plugin that
// needs to do slow work here should do it in its own goroutine, as MemoryPlugin does.
type AfterTurnHook interface {
	AfterTurn(ctx context.Context, rc *RunContext, finalResponse string)
}

// RunContext is the mutable state threaded through one turn. Runner owns creating it and
// advancing History/Inputs between iterations; plugins read and write it from their hooks.
type RunContext struct {
	User         models.User
	TurnCtx      TurnContext
	Model        string
	Inputs       []UserInput
	History      []llm.Message
	SystemPrompt string
	// LastInputTokens is the provider-reported InputTokens from the most recent
	// AfterModelCall this turn — the real prompt size for whatever was just sent, not
	// an estimate. WindowCompactor reads this in AfterTurn to decide whether the live
	// trace-replay window has grown past its token budget.
	LastInputTokens int64
	// Tainted is set once a tool that reads untrusted content (llm.Tool.ReadsUntrusted)
	// has run this turn. From then on tools that write memory are refused, and the
	// turn's answer isn't mined for memories.
	Tainted bool
}

// dispatch calls fn on every plugin implementing hook interface H, stopping at (and
// wrapping, so the failing plugin is identifiable) the first error.
func dispatch[H any](plugins []Plugin, fn func(H) error) error {
	for _, p := range plugins {
		if h, ok := p.(H); ok {
			if err := fn(h); err != nil {
				return fmt.Errorf("plugin %q: %w", p.Name(), err)
			}
		}
	}
	return nil
}

// dispatchVoid is dispatch for hooks with no error return (e.g. AfterTurnHook, which
// runs after the response is already decided and so cannot abort anything).
func dispatchVoid[H any](plugins []Plugin, fn func(H)) {
	for _, p := range plugins {
		if h, ok := p.(H); ok {
			fn(h)
		}
	}
}
