// Package harness defines how agentd drives an agent CLI.
package harness

import (
	"context"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

// Harness starts sessions of one kind of agent CLI.
type Harness interface {
	Info() Info
	// Start launches the process. ctx covers only the launch.
	Start(ctx context.Context, opts Options) (Session, error)
}

type Info struct {
	// Steering means Send may be called during a turn.
	Steering bool
	Resume   bool
	// ReportsReads means the session emits MessageRead.
	ReportsReads bool
	// Compaction means Compact works.
	Compaction bool
}

type Options struct {
	Cwd          string
	Model        string
	SystemPrompt string
	// Env is added to the daemon's environment.
	Env map[string]string
	// ResumeID continues an earlier session. Empty starts a new one.
	ResumeID string
	// PriorCostUSD is what the resumed session has cost so far.
	PriorCostUSD float64
	// BudgetUSD is what the session may still spend.
	BudgetUSD         float64
	AutoCompactTokens int64
}

// Session is a running agent process.
type Session interface {
	// Send hands over a message without waiting for it to be read.
	Send(id, text string) error
	// Compact shrinks the context once the current turn has ended. It is not a turn,
	// but ends with a CompactionEnded.
	Compact() error
	// Interrupt ends the current turn and keeps the session usable.
	Interrupt() error
	// Close lets the process exit until ctx ends, then kills it.
	Close(ctx context.Context) error
	// Events is closed once the process has exited. It must be drained.
	Events() <-chan Event
	// Err explains an exit. Valid after Events is closed.
	Err() error
}

// Event is one of the types below.
type Event interface{ event() }

type (
	// SessionStarted carries the ID to resume the session with.
	SessionStarted struct{ ID string }
	TurnStarted    struct{}
	// MessageRead means a sent message entered the agent's context.
	MessageRead struct{ ID string }
	Text        struct{ Text string }
	Thought     struct{ Text string }
	ToolCall    struct {
		ID, Title string
		Input     map[string]any
	}
	ToolResult struct {
		ID, Output string
		Failed     bool
	}
	// CompactionStarted also reports a compaction that the harness decided on.
	CompactionStarted struct{}
	// Compacted means the context shrank to a size that is not known yet.
	Compacted struct{}
	// CompactionEnded comes after Compacted, or without it on failure.
	CompactionEnded struct {
		// Error is empty on success.
		Error string
		// Usage is nil if the compaction belongs to a turn, which then includes it.
		Usage *pb.Usage
	}
	// ContextUsed reports the context's size. Zero means no news.
	ContextUsed struct {
		Tokens int64 // At the last model call.
		Window int64 // The model's maximum.
	}
	// LimitsReported carries the account's usage limits.
	LimitsReported struct{ Limits *pb.AccountLimits }
	TurnEnded      struct {
		Reason pb.StopReason
		Error  string
		// Usage is this turn's share, not a running total.
		Usage *pb.Usage
		// BudgetSpent is set if the turn ended at Options.BudgetUSD.
		BudgetSpent bool
	}
)

func (SessionStarted) event()    {}
func (TurnStarted) event()       {}
func (MessageRead) event()       {}
func (Text) event()              {}
func (Thought) event()           {}
func (ToolCall) event()          {}
func (ToolResult) event()        {}
func (CompactionStarted) event() {}
func (Compacted) event()         {}
func (CompactionEnded) event()   {}
func (ContextUsed) event()       {}
func (LimitsReported) event()    {}
func (TurnEnded) event()         {}
