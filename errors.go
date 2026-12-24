package resolute

import "errors"

// Sentinel errors for pi-core-agent-go.
var (
	ErrPromptCancelled = errors.New("prompt cancelled by caller context")
	ErrAgentStopped    = errors.New("prompt stopped by caller")
	// ErrToolLeaked is reserved (ADR-0004); not returned — the leak terminal error is the cancellation cause, ToolLeakEvent is the per-call signal.
	ErrToolLeaked   = errors.New("tool execution leaked goroutine")
	ErrToolNotFound = errors.New("tool not found")
	// ErrInvalidToolArguments fails a call whose arguments aren't JSON, such as
	// ones that were cut off. Its text is what the model gets to read.
	ErrInvalidToolArguments = errors.New("tool call was not executed: its arguments are not valid JSON and may have been cut off; re-issue the tool call with complete arguments")
	ErrCompactFailed        = errors.New("compaction failed")
	ErrInvalidModel         = errors.New("invalid model")
	ErrInvalidModelRef      = errors.New("invalid model reference")
	ErrAgentBusy            = errors.New("agent is busy")

	// ErrNoPromptInFlight is returned by Steer and FollowUp when no prompt
	// is currently in flight. It is also the cancel cause of the idle context
	// returned by Agent.Context(), ensuring any stale nested work tied to
	// that context exits immediately rather than leaking.
	ErrNoPromptInFlight = errors.New("no prompt in flight")
	ErrSessionNotFound  = errors.New("session not found")

	// ErrNothingToResume is returned by Agent.Resume when the transcript tail
	// is not tool results (or no session was given): there is no suspended
	// prompt to continue.
	ErrNothingToResume    = errors.New("nothing to resume")
	ErrUnsupportedFeature = errors.New("unsupported feature")
	ErrDuplicateToolName  = errors.New("duplicate tool name")
	ErrUnknownActiveTool  = errors.New("active tool not registered")
	// ErrInvalidToolSchema is returned at registration when a tool carries no
	// parameter schema or an invalid one (upstream #9300).
	ErrInvalidToolSchema = errors.New("tool has no valid parameter schema")
	// ErrSummaryTruncated marks a summarization call that hit the output
	// token limit; the partial summary is rejected, never persisted
	// (upstream #7048).
	ErrSummaryTruncated = errors.New("summary truncated at output token limit")
)
