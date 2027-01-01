package resolute

import "github.com/dev-resolute/resolute-llm-go"

// AgentEvent is a sealed interface for every event that flows on Run.Events.
type AgentEvent interface {
	isAgentEvent()
}

// AgentStartEvent signals the beginning of a run.
type AgentStartEvent struct{}

func (AgentStartEvent) isAgentEvent() {}

// AgentEndEvent signals the end of a run.
type AgentEndEvent struct{ Messages []Message }

func (AgentEndEvent) isAgentEvent() {}

// MessageStartEvent signals the beginning of a message.
type MessageStartEvent struct {
	Role        string
	MessageType string
}

func (MessageStartEvent) isAgentEvent() {}

// MessageEndEvent signals the end of a message.
type MessageEndEvent struct {
	Message    Message
	Usage      *Usage
	Provider   string
	Model      string
	StopReason llm.StopReason
	// ThinkingSent is llm.MessageEndEvent.ThinkingSent: the thinking control
	// the provider was sent, which can differ from the level asked for.
	ThinkingSent string
}

func (MessageEndEvent) isAgentEvent() {}

// TurnStartEvent signals the beginning of a new agent turn.
type TurnStartEvent struct{ Turn int }

func (TurnStartEvent) isAgentEvent() {}

// TurnEndEvent signals the end of an agent turn.
type TurnEndEvent struct {
	Turn       int
	Usage      *Usage
	Provider   string
	Model      string
	StopReason llm.StopReason
	// ThinkingSent is that of the turn's MessageEndEvent; empty when the
	// turn's provider call failed.
	ThinkingSent string
}

func (TurnEndEvent) isAgentEvent() {}

// TextDeltaEvent carries a fragment of assistant text.
type TextDeltaEvent struct {
	Delta string
	// ThoughtSignature is the provider's opaque signature for the text part
	// this delta belongs to (Gemini). Present on at most some deltas — possibly
	// one with an empty Delta — so durable-log consumers retain the last
	// non-empty value; empty for providers without signatures.
	ThoughtSignature []byte
}

func (TextDeltaEvent) isAgentEvent() {}

// ThinkingDeltaEvent carries a fragment of assistant thinking.
type ThinkingDeltaEvent struct {
	Delta string
	// ThoughtSignature behaves as on TextDeltaEvent, for thinking parts.
	ThoughtSignature []byte
}

func (ThinkingDeltaEvent) isAgentEvent() {}

// ToolCallStartEvent signals that a tool call has started.
// v0.9.0 guarantee: fires once per tool call when the call is finalized at the
// provider's ToolCallEndEvent, always carrying complete arguments.
// ThoughtSignature is the provider's opaque per-call signature (Gemini 3);
// nil for providers without one. Event consumers that persist tool calls
// outside the transcript (e.g. a durable harness) must carry it so replayed
// calls keep their signature.
type ToolCallStartEvent struct {
	CallID           string
	ToolName         string
	Args             []byte
	ThoughtSignature []byte
}

func (ToolCallStartEvent) isAgentEvent() {}

// ToolCallEndEvent signals that a tool call has completed.
type ToolCallEndEvent struct {
	CallID   string
	ToolName string
	Result   ToolResult
}

func (ToolCallEndEvent) isAgentEvent() {}

// ToolUpdateEvent carries a partial-result snapshot from a running tool.
// Zero or more are emitted between ToolCallStartEvent and ToolCallEndEvent.
// Updates are ephemeral: events only, never persisted to the transcript.
type ToolUpdateEvent struct {
	CallID string
	Name   string
	Result ToolResult
}

func (ToolUpdateEvent) isAgentEvent() {}

// ToolErrorEvent signals that a tool call errored.
type ToolErrorEvent struct {
	CallID   string
	ToolName string
	Error    error
}

func (ToolErrorEvent) isAgentEvent() {}

// LLMErrorEvent signals an error from the LLM provider.
type LLMErrorEvent struct {
	Error     error
	Transient bool
}

func (LLMErrorEvent) isAgentEvent() {}

// LLMRetryEvent signals a retry attempt.
type LLMRetryEvent struct {
	Provider   string
	Model      string
	Attempt    int
	NextDelay  int64 // milliseconds
	Reason     string
	ServerHint bool
}

func (LLMRetryEvent) isAgentEvent() {}

// ThinkingUnsupportedEvent signals that thinking was requested but unsupported.
type ThinkingUnsupportedEvent struct {
	Requested string
	Provider  string
	Model     string
	Reason    string
}

func (ThinkingUnsupportedEvent) isAgentEvent() {}

// ToolLeakEvent signals that a tool ignored context cancellation.
type ToolLeakEvent struct {
	ToolName string
	CallID   string
	// Duration is milliseconds measured from batch start to leak declaration
	// (≈ time-to-cancellation + ShutdownTimeout) — not the leaked tool's
	// eventual runtime, which is unbounded since the goroutine is still running.
	Duration int64
}

func (ToolLeakEvent) isAgentEvent() {}

// UserMessageEvent signals a user message being processed.
type UserMessageEvent struct{ Message Message }

func (UserMessageEvent) isAgentEvent() {}

// SteerInjectedEvent signals that a steered message has been injected.
type SteerInjectedEvent struct{ Message Message }

func (SteerInjectedEvent) isAgentEvent() {}

// FollowUpInjectedEvent signals that a follow-up message has been injected.
type FollowUpInjectedEvent struct{ Message Message }

func (FollowUpInjectedEvent) isAgentEvent() {}

// CompactionStartEvent signals the start of compaction.
type CompactionStartEvent struct{}

func (CompactionStartEvent) isAgentEvent() {}

// CompactionEndEvent signals the end of compaction.
type CompactionEndEvent struct{}

func (CompactionEndEvent) isAgentEvent() {}
