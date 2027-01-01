package resolute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/dev-resolute/resolute-llm-go"
)

// PromptResult is the terminal value delivered on EventStream.Done.
type PromptResult struct {
	Messages []Message
	Err      error
	// Suspended reports the prompt ended with at least one Suspend-marked
	// tool call pending external resolution (AGENT-25).
	Suspended bool
}

// promptRun holds the execution state of a single in-flight prompt. It is not
// part of the public surface; callers interact with the prompt through the
// EventStream returned by Agent.Prompt and the control methods on *Agent.
type promptRun struct {
	agent         *Agent
	optModel      string            // per-prompt model override (PromptOpts.Model)
	optThinking   llm.ThinkingLevel // per-prompt thinking override (PromptOpts.Thinking)
	providerHints llm.ProviderHints
	model         string            // last resolved model id, for State()
	thinking      llm.ThinkingLevel // last effective thinking level, for State()
	sessionID     SessionID

	mu              sync.Mutex
	phase           AgentPhase
	turn            int
	transcript      []Message
	branchSummaries []BranchSummary
	lastEvent       AgentEvent
	terminated      bool
	// suspended is only ever written and read on the loop goroutine (set in
	// executeTools, read in loop/finish); the mutex in its accessors is
	// defensive, mirroring terminated.
	suspended bool

	// send only via emit — raw sends bypass the eventsClosed guard
	events     chan AgentEvent
	done       chan PromptResult
	steerCh    chan steerMsg
	followUpCh chan Message

	// emitMu serializes emit and closeEvents so a tool goroutine that leaked
	// past ShutdownTimeout cannot send on a closed events channel. Once
	// eventsClosed is set the channel is closed and late emits are dropped.
	emitMu       sync.Mutex
	eventsClosed bool

	startedAt      time.Time
	lastActivityAt time.Time

	// ctx is the inner prompt context derived from the caller's context via
	// context.WithCancelCause. It is stored here so Agent.Context() can
	// expose it as a lifecycle accessor. Stored alongside cancel under
	// cancelMu; set in Agent.Prompt before loop() starts.
	//
	// This deviates from CTX-1 ("never store ctx in structs"): the field is an
	// exposure-only handle for the lifecycle accessor, not a context threaded
	// through call arguments — every function still takes ctx as its first
	// parameter and loop() receives the inner context explicitly. The standard
	// library does the same in net/http.Request, which stores its context for
	// Request.Context(). Sanctioned as deviation 6 in
	// docs/adr/0004-cancellation-deviations.md.
	ctx      context.Context
	cancel   context.CancelCauseFunc
	cancelMu sync.Mutex
}

// stop fire-and-forget cancels the prompt.
func (r *promptRun) stop() {
	r.cancelMu.Lock()
	if r.cancel != nil {
		r.cancel(ErrAgentStopped)
	}
	r.cancelMu.Unlock()
}

// steer enqueues a message for injection at the next safe point.
func (r *promptRun) steer(ctx context.Context, m Message) error {
	select {
	case r.steerCh <- steerMsg{msg: m, injected: make(chan struct{})}:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// followUp enqueues a message for after the current prompt completes.
func (r *promptRun) followUp(ctx context.Context, m Message) error {
	select {
	case r.followUpCh <- m:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// state returns a snapshot of the prompt's current state.
func (r *promptRun) state() AgentState {
	r.mu.Lock()
	defer r.mu.Unlock()
	var pending []PendingToolCall
	return AgentState{
		Phase:            r.phase,
		ActiveModel:      r.model,
		Thinking:         r.thinking,
		SessionID:        r.sessionID,
		TurnNumber:       r.turn,
		TranscriptLen:    len(r.transcript),
		PendingToolCalls: pending,
		StartedAt:        r.startedAt,
		LastActivityAt:   r.lastActivityAt,
	}
}

// transcriptCopy returns a copy of the current transcript.
func (r *promptRun) transcriptCopy() []Message {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Message, len(r.transcript))
	copy(out, r.transcript)
	return out
}

func (r *promptRun) setPhase(p AgentPhase) {
	r.mu.Lock()
	r.phase = p
	r.lastActivityAt = time.Now()
	r.mu.Unlock()
}

func (r *promptRun) setSuspended() {
	r.mu.Lock()
	r.suspended = true
	r.mu.Unlock()
}

func (r *promptRun) isSuspended() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.suspended
}

func (r *promptRun) emit(ev AgentEvent) {
	r.emitMu.Lock()
	defer r.emitMu.Unlock()
	if r.eventsClosed {
		// A tool goroutine that outlived the prompt (leaked past ShutdownTimeout)
		// must not send on the closed events channel.
		return
	}
	r.mu.Lock()
	r.lastEvent = ev
	r.lastActivityAt = time.Now()
	r.mu.Unlock()
	select {
	case r.events <- ev:
		return
	default:
	}
	switch ev.(type) {
	case TurnStartEvent, TurnEndEvent,
		ToolCallStartEvent, ToolCallEndEvent, ToolErrorEvent,
		MessageEndEvent, SteerInjectedEvent, FollowUpInjectedEvent:
		// Turns, tool calls and whole messages are durable execution truth for
		// downstream consumers. Wait for a blocked consumer rather than dropping
		// an unmatched half.
		r.events <- ev
		return
	default:
		// Other events remain lossy to avoid blocking the agent indefinitely.
	}
	select {
	case r.events <- ev:
	case <-time.After(100 * time.Millisecond):
		// Drop event if buffer is full to avoid blocking.
	}
}

// closeEvents closes the events channel under emitMu so it cannot race a late
// emit from a leaked tool goroutine. It is the sender side of the channel and
// must be called exactly once, on loop exit.
func (r *promptRun) closeEvents() {
	r.emitMu.Lock()
	defer r.emitMu.Unlock()
	r.eventsClosed = true
	close(r.events)
}

// finish sets PhaseDone, emits AgentEndEvent, and delivers PromptResult. It is
// the single exit helper for all loop() paths; paths that emit a preceding
// LLMErrorEvent do so before calling finish.
func (r *promptRun) finish(err error) {
	r.setPhase(PhaseDone)
	msgs := r.transcriptCopy()
	r.emit(AgentEndEvent{Messages: msgs})
	r.done <- PromptResult{Messages: msgs, Err: err, Suspended: r.isSuspended()}
}

func (r *promptRun) loadTranscript(ctx context.Context) error {
	msgs, err := r.agent.session.Load(ctx, r.sessionID)
	if err != nil {
		return err
	}
	summaries, err := r.agent.session.LoadBranchSummaries(ctx, r.sessionID)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.transcript = msgs
	r.branchSummaries = summaries
	r.mu.Unlock()
	return nil
}

func (r *promptRun) appendTranscript(ctx context.Context, msgs ...Message) error {
	if err := r.agent.session.Append(ctx, r.sessionID, msgs...); err != nil {
		return err
	}
	r.mu.Lock()
	r.transcript = append(r.transcript, msgs...)
	r.mu.Unlock()
	return nil
}

type steerMsg struct {
	msg      Message
	injected chan struct{}
}

// flushPendingActiveTools drains active-tools changes queued by SetActiveTools
// during this prompt and appends each as an active_tools_change entry. Routing
// the append through appendTranscript keeps the session and the in-memory
// transcript in sync; it runs at the turn-end safe point so the entry lands on a
// turn boundary rather than mid-stream.
func (r *promptRun) flushPendingActiveTools(ctx context.Context) error {
	r.agent.mu.Lock()
	pending := r.agent.pendingActiveTools
	r.agent.pendingActiveTools = nil
	r.agent.mu.Unlock()
	for _, names := range pending {
		if err := r.appendTranscript(ctx, NewActiveToolsChange(names)); err != nil {
			return err
		}
	}
	return nil
}

// asCancellation classifies a terminal error as a prompt cancellation and
// returns the contract error to surface (ADR-0004). A bare parent-context
// cancellation — context.Canceled, propagated when the caller's ctx is done with
// no agent-set cause — maps to ErrPromptCancelled. Agent-set causes
// (ErrAgentStopped, or an already-mapped ErrPromptCancelled) are preserved and
// take precedence. Non-cancellation errors return (err, false) and remain
// provider failures. context.DeadlineExceeded is intentionally not mapped.
func asCancellation(err error) (error, bool) {
	switch {
	case errors.Is(err, ErrAgentStopped):
		return ErrAgentStopped, true
	case errors.Is(err, ErrPromptCancelled), errors.Is(err, context.Canceled):
		return ErrPromptCancelled, true
	}
	return err, false
}

// loop is the main prompt loop.
func (r *promptRun) loop(ctx context.Context) {
	defer r.closeEvents()
	defer close(r.done)
	// Drain the deferral queue on every loop-exit path (success, error,
	// cancellation), guaranteeing no entry is stranded or leaked into the next
	// prompt's session. Registered before running.Add(-1) so it runs after the
	// flag is cleared (defers run LIFO): once cleared, SetActiveTools persists
	// immediately instead of enqueuing, so nothing can race in behind this final
	// drain. Best-effort — the prompt has already concluded.
	defer func() { _ = r.flushPendingActiveTools(ctx) }()
	defer r.agent.running.Add(-1)

	r.emit(AgentStartEvent{})

	if err := r.loadTranscript(ctx); err != nil {
		r.finish(fmt.Errorf("loading transcript: %w", err))
		return
	}

	// Emit MessageStart for the user prompt that was appended before the loop.
	if len(r.transcript) > 0 {
		lastMsg := r.transcript[len(r.transcript)-1]
		if lastMsg.Role == "user" {
			r.emit(MessageStartEvent{Role: "user", MessageType: "text"})
		}
	}

	for {
		hadToolCalls, err := r.runOneTurn(ctx)
		if err != nil {
			if cause, cancelled := asCancellation(err); cancelled {
				// The bounded wait on the in-flight tool batch (executeTools)
				// already honored ShutdownTimeout, so deliver the terminal result
				// directly. A bare caller-ctx cancellation surfaces as
				// ErrPromptCancelled with no spurious LLMErrorEvent.
				r.finish(cause)
				return
			}
			r.emit(LLMErrorEvent{Error: err, Transient: false})
			r.finish(err)
			return
		}

		if err := r.flushPendingActiveTools(ctx); err != nil {
			r.finish(err)
			return
		}

		// Evaluate the predicate on every completed turn, including terminate
		// turns, matching upstream shouldStopAfterTurn side-effect semantics.
		// The return value is only acted on for non-terminate turns; terminate
		// exits unconditionally regardless of the predicate's answer.
		stopAfterTurn := false
		if r.agent.hooks.ShouldStopAfterTurn != nil {
			stopAfterTurn = r.agent.hooks.ShouldStopAfterTurn(ctx, AfterTurnCtx{
				Turn:         r.turn,
				HadToolCalls: hadToolCalls,
			})
		}

		if r.terminated {
			r.finish(nil)
			return
		}

		if r.isSuspended() {
			r.finish(nil)
			return
		}

		if stopAfterTurn {
			r.finish(nil)
			return
		}

		// A queued steer lands here, at the post-batch seam: the current turn's
		// tool batch has fully finished. Drain it non-blocking so it precedes any
		// auto-continue, driving the next LLM call with the steer in context and
		// never skipping pending tool calls mid-batch.
		select {
		case sm := <-r.steerCh:
			if err := r.appendTranscript(ctx, sm.msg); err != nil {
				r.finish(err)
				return
			}
			r.emit(MessageStartEvent{Role: "user", MessageType: "text"})
			r.emit(SteerInjectedEvent{Message: sm.msg})
			close(sm.injected)
			continue
		default:
		}

		// A turn that called tools auto-continues: the Prompt contract spans one
		// or more LLM turns until the model stops calling tools, so the model must
		// see its tool results on the next call. Honor cancellation first so a
		// stopped prompt does not issue another LLM call.
		if hadToolCalls {
			if ctx.Err() != nil {
				cause, _ := asCancellation(context.Cause(ctx))
				r.finish(cause)
				return
			}
			continue
		}

		// The model produced a text-only turn. Drain a queued follow-up, honor
		// cancellation, or finish.
		select {
		case fu := <-r.followUpCh:
			if err := r.appendTranscript(ctx, fu); err != nil {
				r.finish(err)
				return
			}
			r.emit(MessageStartEvent{Role: "user", MessageType: "text"})
			r.emit(FollowUpInjectedEvent{Message: fu})
			continue
		case <-ctx.Done():
			cause, _ := asCancellation(context.Cause(ctx))
			r.finish(cause)
			return
		default:
			r.finish(nil)
			return
		}
	}
}

// runOneTurn executes a single LLM → tools → result turn. It returns whether
// this turn produced any tool calls, which the loop passes to ShouldStopAfterTurn.
func (r *promptRun) runOneTurn(ctx context.Context) (bool, error) {
	r.setPhase(PhaseWaitingLLM)
	r.turn++
	turn := r.turn
	var providerName, modelID string
	var err error
	var turnUsage *Usage
	var stopReason llm.StopReason
	var thinkingSent string
	turnEnded := false
	endTurn := func() {
		if turnEnded {
			return
		}
		turnEnded = true
		r.emit(TurnEndEvent{
			Turn: turn, Usage: turnUsage, Provider: providerName, Model: modelID, StopReason: stopReason,
			ThinkingSent: thinkingSent,
		})
	}
	// Install the finalizer before start delivery and every failure seam,
	// including cancellation immediately after the start event.
	defer endTurn()
	r.emit(TurnStartEvent{Turn: turn})

	if ctx.Err() != nil {
		return false, context.Cause(ctx)
	}

	// Take the turn snapshot from the Agent's current config, overlaid with any
	// per-prompt overrides. Setters called after this point affect the next
	// turn, never this one.
	snap := r.agent.snapshot()
	modelRef := r.optModel
	if modelRef == "" {
		modelRef = snap.model
	}
	providerName, modelID, err = parseModelRef(modelRef)
	if err != nil {
		return false, err
	}
	provider, err := r.agent.providerByName(providerName)
	if err != nil {
		return false, err
	}
	thinking := r.optThinking
	if thinking == llm.ThinkingOff {
		thinking = snap.thinkingLevel
	}
	r.mu.Lock()
	r.model = modelID
	r.thinking = thinking
	r.mu.Unlock()

	contextMsgs := BuildLLMContext(r.transcriptCopy(), r.branchSummaries)
	msgs := r.agent.config.ConvertToLLM(contextMsgs)
	if r.agent.hooks.TransformContext != nil {
		transformed, err := r.agent.hooks.TransformContext(ctx, TransformContextCtx{Messages: contextMsgs})
		if err != nil {
			return false, fmt.Errorf("transform context hook: %w", err)
		}
		msgs = r.agent.config.ConvertToLLM(transformed)
	}
	msgs = applySkillsToSystemPrompt(msgs, snap.skills)

	tools := make([]llm.ToolDef, len(snap.tools))
	for i, t := range snap.tools {
		tools[i] = llm.ToolDef{
			Name:        t.Name(),
			Description: t.Description(),
			Schema:      t.Schema(),
		}
		if st, ok := t.(constrainedSamplingTool); ok {
			tools[i].ConstrainedSampling = st.ToolConstrainedSampling()
		}
	}

	caps := provider.Capabilities(modelID)
	if thinking != llm.ThinkingOff && !caps.Thinking {
		r.emit(ThinkingUnsupportedEvent{
			Requested: fmt.Sprintf("%v", thinking),
			Provider:  provider.Name(),
			Model:     modelID,
			Reason:    "model does not support thinking",
		})
		thinking = llm.ThinkingOff
	}

	req := llm.LLMRequest{
		Model:           modelID,
		Messages:        msgs,
		Tools:           tools,
		Thinking:        thinking,
		ThinkingBudgets: snap.thinkingBudgets,
		ProviderHints:   r.providerHints,
		SessionID:       string(r.sessionID),
		Transport:       snap.transport,
	}

	if r.agent.hooks.BeforeProviderRequest != nil {
		req.OnBeforeRequest = func(headers map[string]string) error {
			return r.agent.hooks.BeforeProviderRequest(ctx, BeforeProviderRequestCtx{
				Provider: provider.Name(),
				Model:    modelID,
				Headers:  headers,
			})
		}
	}
	if r.agent.hooks.AfterProviderResponse != nil {
		req.OnAfterResponse = func(statusCode int, headers map[string]string) {
			r.agent.hooks.AfterProviderResponse(ctx, AfterProviderResponseCtx{
				Provider:   provider.Name(),
				Model:      modelID,
				StatusCode: statusCode,
				Headers:    headers,
			})
		}
	}

	stream := provider.Stream(ctx, req)

	var toolCalls []llm.ToolCallContent
	var assistantText strings.Builder
	// textThoughtSignature retains the last non-empty signature seen on text
	// deltas: providers attach it to a single delta of the part (possibly one
	// with an empty Delta), not to every delta.
	var textThoughtSignature []byte
	var messageStarted bool
	var assistantMsg Message

	for ev := range stream.Events {
		switch e := ev.(type) {
		case llm.TextDeltaEvent:
			if len(e.ThoughtSignature) > 0 {
				textThoughtSignature = e.ThoughtSignature
			}
			if !messageStarted {
				messageStarted = true
				r.emit(MessageStartEvent{Role: "assistant", MessageType: "text"})
			}
			assistantText.WriteString(e.Delta)
			r.emit(TextDeltaEvent{Delta: e.Delta, ThoughtSignature: e.ThoughtSignature})
		case llm.ThinkingDeltaEvent:
			if !messageStarted {
				messageStarted = true
				r.emit(MessageStartEvent{Role: "assistant", MessageType: "thinking"})
			}
			r.emit(ThinkingDeltaEvent{Delta: e.Delta, ThoughtSignature: e.ThoughtSignature})
		case llm.ToolCallStartEvent:
			// Deliberately not collected: providers that stream arguments
			// incrementally (openai-compat) finalize them only on
			// ToolCallEndEvent. The agent-level ToolCallStartEvent fires once
			// the call is complete so consumers (and the harness durable log)
			// always see finalized arguments.
		case llm.ToolCallEndEvent:
			toolCalls = append(toolCalls, llm.ToolCallContent{
				CallID:           e.CallID,
				ToolName:         e.ToolName,
				Args:             e.Args,
				ThoughtSignature: e.ThoughtSignature,
			})
			r.emit(ToolCallStartEvent{CallID: e.CallID, ToolName: e.ToolName, Args: storableArgs(e.Args), ThoughtSignature: e.ThoughtSignature})
		case llm.LLMErrorEvent:
			if e.Transient {
				r.emit(LLMErrorEvent{Error: e.Error, Transient: true})
			} else {
				return false, fmt.Errorf("llm error: %w", e.Error)
			}
		case llm.LLMRetryEvent:
			r.emit(LLMRetryEvent{
				Provider:   e.Provider,
				Model:      e.Model,
				Attempt:    e.Attempt,
				NextDelay:  int64(e.NextDelay / time.Millisecond),
				Reason:     e.Reason,
				ServerHint: e.ServerHint,
			})
		case llm.UsageEvent:
			// At most one per stream (llm v0.15.0 contract); stamped onto the
			// turn's last assistant message below.
			turnUsage = &Usage{
				InputTokens: e.InputTokens, CacheReadTokens: e.CacheReadTokens, CacheWriteTokens: e.CacheWriteTokens,
				OutputTokens: e.OutputTokens, ThinkingTokens: e.ThinkingTokens, PromptTokens: e.PromptTokens,
			}
		case llm.MessageEndEvent:
			stopReason, thinkingSent = e.StopReason, e.ThinkingSent
			if assistantText.Len() > 0 || len(textThoughtSignature) > 0 {
				assistantMsg = NewTextWithSignature("assistant", assistantText.String(), textThoughtSignature)
			}
			r.emit(MessageEndEvent{
				Message: assistantMsg, Usage: turnUsage, Provider: provider.Name(), Model: modelID, StopReason: stopReason,
				ThinkingSent: thinkingSent,
			})
		}
	}

	result := <-stream.Done
	if result.Err != nil {
		return false, fmt.Errorf("llm stream: %w", result.Err)
	}

	var turnMessages []Message
	if assistantText.Len() > 0 || len(textThoughtSignature) > 0 {
		// A signature with no visible text still persists: Gemini attaches
		// signatures to empty-text parts and requires them echoed back
		// (upstream #7362).
		turnMessages = append(turnMessages, NewTextWithSignature("assistant", assistantText.String(), textThoughtSignature))
	}
	for _, tc := range toolCalls {
		turnMessages = append(turnMessages, NewToolCallWithSignature("assistant", tc.CallID, tc.ToolName, storableArgs(tc.Args), tc.ThoughtSignature))
	}
	// Exactly one message per turn carries the turn's provider usage: the last
	// assistant message produced (upstream attaches usage per response; our
	// turn spans several per-part messages).
	if turnUsage != nil && len(turnMessages) > 0 {
		turnMessages[len(turnMessages)-1] = turnMessages[len(turnMessages)-1].WithUsage(*turnUsage)
	}
	for _, m := range turnMessages {
		assistantMsg = m
		if err := r.appendTranscript(ctx, m); err != nil {
			return false, err
		}
	}

	endTurn()

	hadToolCalls := len(toolCalls) > 0
	if hadToolCalls {
		if stopReason == llm.StopReasonLength {
			// A "length" stop means the output was cut off by the token
			// limit, so every tool call in the message may carry truncated
			// arguments. Fail them all instead of executing potentially
			// borked calls (upstream #6285); the loop continues so the model
			// can re-issue them.
			if err := r.failTruncatedToolCalls(ctx, toolCalls); err != nil {
				return false, err
			}
			return true, nil
		}
		if err := r.executeTools(ctx, toolCalls, snap.tools); err != nil {
			return false, err
		}
	}
	return hadToolCalls, nil
}

// hasInvalidArgs reports whether a provider passed on arguments that aren't
// JSON. No arguments at all are fine.
func hasInvalidArgs(args json.RawMessage) bool {
	return len(args) > 0 && !json.Valid(args)
}

// storableArgs replaces arguments that can't be marshalled, so that the call
// stays in the transcript. Without it, the model would get a result for a call
// it never made.
func storableArgs(args json.RawMessage) json.RawMessage {
	if len(args) == 0 {
		return nil
	}
	if hasInvalidArgs(args) {
		return json.RawMessage(`{}`)
	}
	return args
}

// failTruncatedToolCalls synthesizes an error result for every tool call in a
// length-truncated assistant message instead of executing it. Streamed
// arguments can parse yet be silently incomplete, so none are safe to run;
// each call gets an error result so the provider never sees a dangling call.
func (r *promptRun) failTruncatedToolCalls(ctx context.Context, calls []llm.ToolCallContent) error {
	for _, tc := range calls {
		result := ToolResult{
			Content: fmt.Sprintf("Tool call %q was not executed: the response hit the output token limit, so its arguments may be truncated. Re-issue the tool call with complete arguments.", tc.ToolName),
			IsError: true,
		}
		r.emit(ToolCallEndEvent{CallID: tc.CallID, ToolName: tc.ToolName, Result: result})
		if err := r.appendTranscript(ctx, NewToolResultMsg(tc.CallID, tc.ToolName, result)); err != nil {
			return err
		}
	}
	return nil
}

// preparedCall is the outcome of preflighting one tool call. When immediate is
// true the call is not executed and err carries the per-call failure (unknown
// tool, invalid arguments or BeforeToolCall rejection); otherwise tool and args are ready to run.
type preparedCall struct {
	callID    string
	name      string
	args      json.RawMessage
	tool      RegisteredTool
	immediate bool
	err       error
}

// toolOutcome collects one tool call's result. It is indexed by the call's
// position in the assistant message so results persist in source order
// regardless of completion order.
type toolOutcome struct {
	callID string
	name   string
	result ToolResult
	err    error
}

// toolBatch is the in-flight state of one parallel tool execution, shared
// between the goroutines that run the tools and awaitToolBatch. completed[i] is
// set under mu when call i's goroutine finishes, so a cancellation timeout can
// distinguish honored calls from leaked ones.
type toolBatch struct {
	wg        sync.WaitGroup
	mu        sync.Mutex
	completed []bool
	preps     []preparedCall
	startedAt time.Time
}

// awaitToolBatch waits for the tool batch to finish. On cancellation it grants
// the in-flight tools ShutdownTimeout to honor the cancelled ctx; if they do not
// return in time it emits a ToolLeakEvent per still-running call and reports the
// batch as leaked. A leaked batch is abandoned: its goroutines keep running but
// their late writes are dropped — emit is guarded and the result slice is never
// re-read after a leak. Each ToolLeakEvent's Duration is measured from batch
// start at leak declaration (≈ time-to-cancellation + ShutdownTimeout), not the
// leaked tool's eventual runtime — the tool is still running when it is emitted.
func (r *promptRun) awaitToolBatch(ctx context.Context, b *toolBatch) (leaked bool) {
	waitDone := make(chan struct{})
	go func() {
		b.wg.Wait()
		close(waitDone)
	}()

	select {
	case <-waitDone:
		return false
	case <-ctx.Done():
	}

	r.setPhase(PhaseShuttingDown)
	timeout := r.agent.config.ShutdownTimeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	select {
	case <-waitDone:
		return false
	case <-time.After(timeout):
	}

	b.mu.Lock()
	var leakedCalls []preparedCall
	for i := range b.preps {
		if b.preps[i].immediate || b.completed[i] {
			continue
		}
		leakedCalls = append(leakedCalls, b.preps[i])
	}
	b.mu.Unlock()

	for _, p := range leakedCalls {
		r.emit(ToolLeakEvent{
			ToolName: p.name,
			CallID:   p.callID,
			Duration: time.Since(b.startedAt).Milliseconds(),
		})
	}
	return true
}

func (r *promptRun) executeTools(ctx context.Context, toolCalls []llm.ToolCallContent, tools []RegisteredTool) error {
	r.setPhase(PhaseExecutingTools)
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}

	// Preflight (sequential, source order): resolve each tool and run its
	// BeforeToolCall hook. Once the prompt is aborted — e.g. a hook stops it —
	// stop preparing the remaining siblings; no preflight or work proceeds after
	// cancellation.
	preps := make([]preparedCall, len(toolCalls))
	for i, tc := range toolCalls {
		if ctx.Err() != nil {
			break
		}
		preps[i] = r.prepareToolCall(ctx, tc, tools)
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}

	// Execution (parallel, bounded by MaxParallelTools): runnable calls run
	// concurrently, each emitting its tool-end event as it finalizes (completion
	// order). Immediate outcomes are recorded in place.
	results := make([]toolOutcome, len(toolCalls))
	batch := &toolBatch{
		completed: make([]bool, len(toolCalls)),
		preps:     preps,
		startedAt: time.Now(),
	}
	sema := make(chan struct{}, r.agent.config.MaxParallelTools)
	if r.agent.config.MaxParallelTools == 0 {
		sema = nil // unbounded
	}
	for i := range preps {
		p := preps[i]
		if p.immediate {
			results[i] = toolOutcome{callID: p.callID, name: p.name, err: p.err}
			continue
		}
		batch.wg.Add(1)
		go func(idx int, p preparedCall) {
			defer batch.wg.Done()
			if sema != nil {
				sema <- struct{}{}
				defer func() { <-sema }()
			}

			var res ToolResult
			var err error
			if st, ok := p.tool.(streamingTool); ok {
				res, err = st.ExecuteStream(ctx, p.callID, p.args, func(partial ToolResult) {
					r.emit(ToolUpdateEvent{CallID: p.callID, Name: p.tool.Name(), Result: partial})
				})
			} else {
				res, err = p.tool.Execute(ctx, p.callID, p.args)
			}
			if err != nil {
				res = ToolResult{Content: err.Error(), IsError: true}
			}
			if r.agent.hooks.AfterToolCall != nil {
				if herr := r.agent.hooks.AfterToolCall(ctx, AfterToolCallCtx{CallID: p.callID, ToolName: p.name, Result: res}); herr != nil {
					res = ToolResult{Content: herr.Error(), IsError: true}
				}
			}

			results[idx] = toolOutcome{callID: p.callID, name: p.name, result: res}
			batch.mu.Lock()
			batch.completed[idx] = true
			batch.mu.Unlock()
			r.emit(ToolCallEndEvent{CallID: p.callID, ToolName: p.name, Result: res})
		}(i, p)
	}

	// A tool that ignores its cancelled ctx must not hang the prompt: bound the
	// wait by ShutdownTimeout. A leaked batch is abandoned without reading
	// results, so the leaked goroutines' late writes cannot corrupt the transcript.
	if r.awaitToolBatch(ctx, batch) {
		return context.Cause(ctx)
	}

	if len(results) > 0 {
		allTerminate := true
		for _, res := range results {
			if res.err != nil || !res.result.Terminate {
				allTerminate = false
				break
			}
		}
		if allTerminate {
			r.mu.Lock()
			r.terminated = true
			r.mu.Unlock()
			return nil
		}
	}

	// Persist tool results in assistant source order. Any per-call error — an
	// unknown tool, a BeforeToolCall rejection, an execute failure, or an
	// AfterToolCall failure — lands as an error result carrying the error text,
	// never an empty success. A Suspend-marked result persists nothing: the
	// pending tool_call stays in the transcript as the suspension point.
	suspended := false
	for _, res := range results {
		if res.err == nil && res.result.Suspend {
			suspended = true
			continue
		}
		content := res.result.Content
		isErr := res.result.IsError
		if res.err != nil {
			content = res.err.Error()
			isErr = true
		}
		msg := NewToolResultMsg(res.callID, res.name, ToolResult{
			Content: content,
			Data:    res.result.Data,
			IsError: isErr,
			Images:  res.result.Images,
		})
		if err := r.appendTranscript(ctx, msg); err != nil {
			return err
		}
	}
	if suspended {
		r.setSuspended()
	}

	return nil
}

// prepareToolCall resolves a tool call's handler and runs the BeforeToolCall
// hook. A missing tool, invalid arguments or a hook rejection returns an
// immediate failure (its ToolErrorEvent already emitted); otherwise the returned
// preparedCall is ready to execute.
func (r *promptRun) prepareToolCall(ctx context.Context, tc llm.ToolCallContent, tools []RegisteredTool) preparedCall {
	tool, ok := findTool(tools, tc.ToolName)
	if !ok {
		r.emit(ToolErrorEvent{CallID: tc.CallID, ToolName: tc.ToolName, Error: ErrToolNotFound})
		return preparedCall{callID: tc.CallID, name: tc.ToolName, immediate: true, err: ErrToolNotFound}
	}

	if hasInvalidArgs(tc.Args) {
		r.emit(ToolErrorEvent{CallID: tc.CallID, ToolName: tc.ToolName, Error: ErrInvalidToolArguments})
		return preparedCall{callID: tc.CallID, name: tc.ToolName, immediate: true, err: ErrInvalidToolArguments}
	}

	args := tc.Args
	if r.agent.hooks.BeforeToolCall != nil {
		hookCtx := BeforeToolCallCtx{CallID: tc.CallID, ToolName: tc.ToolName, Args: args}
		if err := r.agent.hooks.BeforeToolCall(ctx, hookCtx); err != nil {
			r.emit(ToolErrorEvent{CallID: tc.CallID, ToolName: tc.ToolName, Error: err})
			return preparedCall{callID: tc.CallID, name: tc.ToolName, immediate: true, err: err}
		}
		args = hookCtx.Args
	}

	return preparedCall{callID: tc.CallID, name: tc.ToolName, args: args, tool: tool}
}

func findTool(tools []RegisteredTool, name string) (RegisteredTool, bool) {
	for _, t := range tools {
		if t.Name() == name {
			return t, true
		}
	}
	return nil, false
}
