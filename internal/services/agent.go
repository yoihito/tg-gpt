package services

import (
	"context"
)

// Agent describes one agent: its model, system prompt, and tools. It carries no
// plugins — those are fixed on whichever Runner executes it, so the same Agent can
// get different side effects depending on which Runner runs it.
type Agent struct {
	Name              string
	Model             string
	BuildSystemPrompt func(ctx context.Context) (string, error)
	Tools             *ToolSet
	// MaxSteps overrides the package default (maxSteps) when > 0.
	MaxSteps int
}
