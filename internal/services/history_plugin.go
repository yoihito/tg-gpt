package services

import (
	"context"

	"vadimgribanov.com/tg-gpt/internal/llm"
)

// HistoryPlugin composes TraceStore and Retriever into the memory side effects every
// turn needs — retrieval before the model is called and trace persistence after — so a
// single instance can be shared across every Runner/Agent that wants them (the
// same singleton-service pattern already used elsewhere in this package). Post-turn
// consolidation is deliberately NOT here — see MemoryExtractionPlugin — since it's only
// appropriate for turns driven by something the user actually said, and attaching
// plugins per-Runner (not per-Agent) is how a scheduled action's turn gets trace
// journaling and retrieval without also triggering fact/preference extraction from its
// own synthetic "[Scheduled reminder action triggered]" input.
type HistoryPlugin struct {
	trace     *TraceStore
	retriever *Retriever
}

func NewHistoryPlugin(trace *TraceStore, retriever *Retriever) *HistoryPlugin {
	return &HistoryPlugin{trace: trace, retriever: retriever}
}

func (p *HistoryPlugin) Name() string { return "history" }

var (
	_ BeforeTurnHook     = (*HistoryPlugin)(nil)
	_ AfterModelCallHook = (*HistoryPlugin)(nil)
	_ AfterToolCallHook  = (*HistoryPlugin)(nil)
)

func (p *HistoryPlugin) BeforeTurn(ctx context.Context, rc *RunContext) error {
	queryText := joinUserInputText(rc.Inputs)
	retrieved, err := p.retriever.Retrieve(ctx, rc.TurnCtx, queryText)
	if err != nil {
		return err
	}
	history := p.retriever.AssemblePrompt(rc.SystemPrompt, retrieved)
	rc.History = p.retriever.AppendRetrievalContext(history, retrieved)
	return nil
}

func (p *HistoryPlugin) AfterModelCall(ctx context.Context, rc *RunContext, msg llm.Message, usage llm.Usage) error {
	_, err := p.trace.AppendModelMsg(rc.TurnCtx, msg, rc.Model, 0)
	return err
}

func (p *HistoryPlugin) AfterToolCall(ctx context.Context, rc *RunContext, call llm.ToolCall, result string, toolErr error) error {
	_, err := p.trace.AppendToolResult(rc.TurnCtx, call.ID, call.Name, result)
	return err
}

// MemoryExtractionPlugin triggers post-turn fact/preference extraction from what the user
// said. Split out from HistoryPlugin so it can be attached only to the chat Runner — a
// scheduled action's input is a synthetic system-generated message, not something the
// user said, so extracting "facts" from it would just be noise and wasted model calls.
type MemoryExtractionPlugin struct {
	consolidator *MemoryConsolidator
}

func NewMemoryExtractionPlugin(consolidator *MemoryConsolidator) *MemoryExtractionPlugin {
	return &MemoryExtractionPlugin{consolidator: consolidator}
}

func (p *MemoryExtractionPlugin) Name() string { return "memory_extraction" }

var _ AfterTurnHook = (*MemoryExtractionPlugin)(nil)

func (p *MemoryExtractionPlugin) AfterTurn(ctx context.Context, rc *RunContext, finalResponse string) {
	queryText := joinUserInputText(rc.Inputs)
	if rc.Tainted {
		// The answer may repeat injected web content; learn only from the user's words.
		finalResponse = ""
	}
	go p.consolidator.EndTurn(context.WithoutCancel(ctx), rc.TurnCtx, queryText, finalResponse)
}
