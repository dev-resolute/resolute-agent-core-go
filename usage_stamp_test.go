package resolute

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dev-resolute/resolute-llm-go"
)

func TestMessageWithUsageStampsAndReads(t *testing.T) {
	t.Parallel()
	u := Usage{InputTokens: 100, OutputTokens: 42}

	// given messages of every built-in shape
	sig := []byte("sig")
	plain := NewText("assistant", "hello").WithUsage(u)
	signed := NewTextWithSignature("assistant", "hello", sig).WithUsage(u)
	call := NewToolCallWithSignature("assistant", "c1", "echo", echoArgs("ping"), sig).WithUsage(u)

	// then usage round-trips through the body, and prior fields survive
	for name, m := range map[string]Message{"plain text": plain, "signed text": signed, "tool call": call} {
		got := m.Usage()
		if got == nil || *got != u {
			t.Errorf("%s: Usage() = %+v, want %+v", name, got, u)
		}
	}
	if plain.Text() != "hello" {
		t.Errorf("plain text Text() = %q, want hello", plain.Text())
	}
	if signed.Text() != "hello" || !bytes.Equal(signed.TextThoughtSignature(), sig) {
		t.Errorf("signed text = {%q, %q}, want {hello, %q}", signed.Text(), signed.TextThoughtSignature(), sig)
	}
	callID, _, _, ok := call.ToolCall()
	if !ok || callID != "c1" || !bytes.Equal(call.ToolCallThoughtSignature(), sig) {
		t.Errorf("tool call fields after WithUsage = (%q, %v, %q), want (c1, true, %q)",
			callID, ok, call.ToolCallThoughtSignature(), sig)
	}
}

func TestMessageUsageAbsentYieldsNil(t *testing.T) {
	t.Parallel()
	// given pre-usage-transcript shapes
	for _, m := range []Message{
		NewText("assistant", "hello"),
		NewTextWithSignature("assistant", "hello", []byte("sig")),
		NewToolCall("assistant", "c1", "echo", echoArgs("ping")),
	} {
		if got := m.Usage(); got != nil {
			t.Errorf("Usage() on %s body = %+v, want nil", m.Type, got)
		}
	}
}

func TestTurnEndCarriesLosslessUsageAndStopReason(t *testing.T) {
	t.Parallel()

	wantUsage := Usage{
		InputTokens: 70, CacheReadTokens: 20, CacheWriteTokens: 10,
		OutputTokens: 30, ThinkingTokens: 20, PromptTokens: 100,
	}
	tests := []struct {
		name           string
		emit           func(chan<- llm.LLMEvent)
		wantErr        bool
		wantMessageEnd bool
		wantStop       llm.StopReason
		wantThinking   string
	}{
		{
			name: "completed text message",
			emit: func(events chan<- llm.LLMEvent) {
				events <- llm.TextDeltaEvent{Delta: "answer"}
				events <- llm.UsageEvent(wantUsageEvent(wantUsage))
				events <- llm.MessageEndEvent{StopReason: llm.StopReasonStop, ThinkingSent: "low"}
			},
			wantMessageEnd: true,
			wantStop:       llm.StopReasonStop,
			wantThinking:   "low",
		},
		{
			name: "empty completed message retains usage",
			emit: func(events chan<- llm.LLMEvent) {
				events <- llm.UsageEvent(wantUsageEvent(wantUsage))
				events <- llm.MessageEndEvent{StopReason: llm.StopReasonStop}
			},
			wantMessageEnd: true,
			wantStop:       llm.StopReasonStop,
		},
		{
			name: "failed call retains observed usage on turn end",
			emit: func(events chan<- llm.LLMEvent) {
				events <- llm.UsageEvent(wantUsageEvent(wantUsage))
				events <- llm.LLMErrorEvent{Error: errors.New("provider failed")}
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := &loopProvider{emit: func(_ int, _ llm.LLMRequest, events chan<- llm.LLMEvent) {
				tt.emit(events)
			}}
			a, err := NewAgent(AgentConfig{Providers: []llm.LLMProvider{provider}, DefaultModel: "test/model"})
			if err != nil {
				t.Fatalf("NewAgent: %v", err)
			}
			stream, err := a.Prompt(context.Background(), NewText("user", "go"), PromptOpts{})
			if err != nil {
				t.Fatalf("Prompt: %v", err)
			}
			events, result := drain(t, stream)
			if (result.Err != nil) != tt.wantErr {
				t.Fatalf("result.Err = %v, want error: %v", result.Err, tt.wantErr)
			}

			var turnEnds []TurnEndEvent
			var messageEnds []MessageEndEvent
			for _, event := range events {
				switch e := event.(type) {
				case TurnEndEvent:
					turnEnds = append(turnEnds, e)
				case MessageEndEvent:
					messageEnds = append(messageEnds, e)
				}
			}
			if len(turnEnds) != 1 {
				t.Fatalf("TurnEndEvents = %d, want 1", len(turnEnds))
			}
			turnEnd := turnEnds[0]
			if turnEnd.Usage == nil || *turnEnd.Usage != wantUsage {
				t.Errorf("TurnEndEvent.Usage = %+v, want %+v", turnEnd.Usage, wantUsage)
			}
			if turnEnd.Provider != "test" || turnEnd.Model != "model" || turnEnd.StopReason != tt.wantStop {
				t.Errorf("TurnEndEvent metadata = {%q %q %q}, want {test model %q}", turnEnd.Provider, turnEnd.Model, turnEnd.StopReason, tt.wantStop)
			}

			if turnEnd.ThinkingSent != tt.wantThinking {
				t.Errorf("TurnEndEvent.ThinkingSent = %q, want %q", turnEnd.ThinkingSent, tt.wantThinking)
			}

			wantMessageEnds := 0
			if tt.wantMessageEnd {
				wantMessageEnds = 1
			}
			if len(messageEnds) != wantMessageEnds {
				t.Fatalf("MessageEndEvents = %d, want %d", len(messageEnds), wantMessageEnds)
			}
			if tt.wantMessageEnd {
				messageEnd := messageEnds[0]
				if messageEnd.Usage == nil || *messageEnd.Usage != wantUsage {
					t.Errorf("MessageEndEvent.Usage = %+v, want %+v", messageEnd.Usage, wantUsage)
				}
				if messageEnd.Provider != "test" || messageEnd.Model != "model" || messageEnd.StopReason != tt.wantStop {
					t.Errorf("MessageEndEvent metadata = {%q %q %q}, want {test model %q}", messageEnd.Provider, messageEnd.Model, messageEnd.StopReason, tt.wantStop)
				}
				if messageEnd.ThinkingSent != tt.wantThinking {
					t.Errorf("MessageEndEvent.ThinkingSent = %q, want %q", messageEnd.ThinkingSent, tt.wantThinking)
				}
			}
		})
	}
}

func TestTurnLifecycleEventsWaitForBlockedConsumer(t *testing.T) {
	t.Parallel()
	want := Usage{InputTokens: 10, CacheReadTokens: 20, CacheWriteTokens: 30, OutputTokens: 40, ThinkingTokens: 50, PromptTokens: 60}
	provider := &loopProvider{emit: func(_ int, _ llm.LLMRequest, events chan<- llm.LLMEvent) {
		events <- llm.UsageEvent(wantUsageEvent(want))
		events <- llm.MessageEndEvent{StopReason: llm.StopReasonStop}
	}}
	a, err := NewAgent(AgentConfig{
		Providers: []llm.LLMProvider{provider}, DefaultModel: "test/model", EventBufferSize: 1,
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	stream, err := a.Prompt(context.Background(), NewText("user", "go"), PromptOpts{})
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	var first AgentEvent
	for event := range stream.Events {
		if _, ok := event.(TurnStartEvent); ok {
			first = event
			break
		}
	}
	if first == nil {
		t.Fatal("stream closed before TurnStartEvent")
	}

	// Leave the one-slot consumer buffer occupied beyond the legacy 100 ms
	// drop window. TurnEndEvent must wait for the consumer, not disappear.
	time.Sleep(250 * time.Millisecond)
	events := []AgentEvent{first}
	for event := range stream.Events {
		events = append(events, event)
	}
	if result := <-stream.Done; result.Err != nil {
		t.Fatalf("PromptResult.Err = %v", result.Err)
	}
	var starts, ends int
	for _, event := range events {
		switch e := event.(type) {
		case TurnStartEvent:
			starts++
		case TurnEndEvent:
			ends++
			if e.Usage == nil || *e.Usage != want {
				t.Errorf("TurnEndEvent.Usage = %+v, want %+v", e.Usage, want)
			}
		}
	}
	if starts != 1 || ends != 1 {
		t.Fatalf("turn lifecycle events = %d starts / %d ends, want exactly one pair", starts, ends)
	}
}

func TestCancellationImmediatelyAfterTurnStartEmitsTurnEnd(t *testing.T) {
	t.Parallel()
	provider := &loopProvider{emit: func(_ int, _ llm.LLMRequest, events chan<- llm.LLMEvent) {
		events <- llm.MessageEndEvent{StopReason: llm.StopReasonStop}
	}}
	a, err := NewAgent(AgentConfig{Providers: []llm.LLMProvider{provider}, DefaultModel: "test/model"})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := &promptRun{agent: a, events: make(chan AgentEvent)}
	returned := make(chan error, 1)
	go func() {
		_, err := run.runOneTurn(ctx)
		returned <- err
	}()
	// Cancel while the unbuffered start delivery is blocked. Once received,
	// runOneTurn reaches its immediate ctx check before provider resolution.
	cancel()
	first := <-run.events
	if _, ok := first.(TurnStartEvent); !ok {
		t.Fatalf("first event = %T, want TurnStartEvent", first)
	}
	var end TurnEndEvent
	select {
	case event := <-run.events:
		var ok bool
		end, ok = event.(TurnEndEvent)
		if !ok {
			t.Fatalf("event after cancellation = %T, want TurnEndEvent", event)
		}
	case <-time.After(time.Second):
		t.Fatal("no TurnEndEvent after cancellation immediately after turn start")
	}
	if err := <-returned; !errors.Is(err, context.Canceled) {
		t.Fatalf("runOneTurn error = %v, want context.Canceled", err)
	}
	if end.Usage != nil || end.Provider != "" || end.Model != "" || end.StopReason != llm.StopReasonUnknown {
		t.Fatalf("cancelled TurnEndEvent = %+v, want unknown metadata and nil usage", end)
	}
}

func TestToolOnlyTurnStillReportsUsage(t *testing.T) {
	t.Parallel()

	want := Usage{
		InputTokens: 70, CacheReadTokens: 20, CacheWriteTokens: 10,
		OutputTokens: 30, ThinkingTokens: 20, PromptTokens: 100,
	}
	provider := &loopProvider{emit: func(_ int, _ llm.LLMRequest, events chan<- llm.LLMEvent) {
		events <- llm.ToolCallEndEvent{CallID: "c1", ToolName: "echo", Args: echoArgs("ping")}
		events <- llm.UsageEvent(wantUsageEvent(want))
		events <- llm.MessageEndEvent{StopReason: llm.StopReasonToolUse}
	}}
	echo := NewTool(Tool[echoParams]{
		Name: "echo", Description: "echo",
		Execute: func(_ context.Context, _ echoParams) (ToolResult, error) {
			return ToolResult{Content: "ok"}, nil
		},
	})
	a, err := NewAgent(AgentConfig{
		Providers: []llm.LLMProvider{provider}, DefaultModel: "test/model", Tools: []RegisteredTool{echo},
		Hooks: Hooks{ShouldStopAfterTurn: func(context.Context, AfterTurnCtx) bool { return true }},
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	stream, err := a.Prompt(context.Background(), NewText("user", "go"), PromptOpts{})
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	events, result := drain(t, stream)
	if result.Err != nil {
		t.Fatalf("result.Err = %v, want nil", result.Err)
	}

	var turnEnd *TurnEndEvent
	var messageEnd *MessageEndEvent
	for _, event := range events {
		switch e := event.(type) {
		case TurnEndEvent:
			turnEnd = &e
		case MessageEndEvent:
			messageEnd = &e
		}
	}
	if turnEnd == nil || turnEnd.Usage == nil || *turnEnd.Usage != want {
		t.Errorf("TurnEndEvent = %+v, want usage %+v", turnEnd, want)
	}
	if messageEnd == nil || messageEnd.Usage == nil || *messageEnd.Usage != want {
		t.Errorf("MessageEndEvent = %+v, want usage %+v", messageEnd, want)
	}
	if turnEnd != nil && (turnEnd.Provider != "test" || turnEnd.Model != "model" || turnEnd.StopReason != llm.StopReasonToolUse) {
		t.Errorf("TurnEndEvent metadata = {%q %q %q}, want {test model toolUse}", turnEnd.Provider, turnEnd.Model, turnEnd.StopReason)
	}
	if messageEnd != nil && (messageEnd.Provider != "test" || messageEnd.Model != "model" || messageEnd.StopReason != llm.StopReasonToolUse) {
		t.Errorf("MessageEndEvent metadata = {%q %q %q}, want {test model toolUse}", messageEnd.Provider, messageEnd.Model, messageEnd.StopReason)
	}

	for _, m := range result.Messages {
		if m.Type == "tool_call" {
			if got := m.Usage(); got == nil || *got != want {
				t.Errorf("tool_call Usage() = %+v, want %+v", got, want)
			}
		}
	}
}

func TestCompactionUsesLosslessUsage(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	session, sid := buildCompactableSession(t)
	want := Usage{
		InputTokens: 70, CacheReadTokens: 20, CacheWriteTokens: 10,
		OutputTokens: 30, ThinkingTokens: 20, PromptTokens: 100,
	}
	usage := wantUsageEvent(want)
	provider := &usageEmittingProvider{
		texts:  []string{"## Goal\nsummarized"},
		usages: []*llm.UsageEvent{&usage},
	}
	agent, err := NewAgent(AgentConfig{
		Providers: []llm.LLMProvider{provider}, DefaultModel: "test/model",
		Session: session, KeepRecentTokens: 50,
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	result, err := agent.Compact(ctx, CompactOpts{SessionID: sid})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if result.Summary.Usage == nil || *result.Summary.Usage != want {
		t.Errorf("BranchSummary.Usage = %+v, want %+v", result.Summary.Usage, want)
	}
}

func wantUsageEvent(u Usage) llm.UsageEvent {
	return llm.UsageEvent{
		InputTokens: u.InputTokens, CacheReadTokens: u.CacheReadTokens, CacheWriteTokens: u.CacheWriteTokens,
		OutputTokens: u.OutputTokens, ThinkingTokens: u.ThinkingTokens, PromptTokens: u.PromptTokens,
	}
}

// The prompt loop stamps the turn's provider usage onto the last assistant
// message the turn produces — the text message for a text-only turn.
func TestTurnUsageStampsTextMessage(t *testing.T) {
	t.Parallel()

	provider := &loopProvider{
		emit: func(call int, _ llm.LLMRequest, events chan<- llm.LLMEvent) {
			events <- llm.TextDeltaEvent{Delta: "answer"}
			events <- llm.UsageEvent{InputTokens: 100, OutputTokens: 42}
			events <- llm.MessageEndEvent{}
		},
	}
	a, err := NewAgent(AgentConfig{
		Providers:    []llm.LLMProvider{provider},
		DefaultModel: "test/model",
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	stream, err := a.Prompt(context.Background(), NewText("user", "go"), PromptOpts{})
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	_, result := drain(t, stream)
	if result.Err != nil {
		t.Fatalf("result.Err = %v, want nil", result.Err)
	}

	var stamped bool
	for _, m := range result.Messages {
		if m.Type == "text" && m.Role == "assistant" {
			stamped = true
			got := m.Usage()
			if got == nil || *got != (Usage{InputTokens: 100, OutputTokens: 42}) {
				t.Errorf("assistant text Usage() = %+v, want {100 42}", got)
			}
		}
	}
	if !stamped {
		t.Fatal("no assistant text message in transcript")
	}
}

// For a tool-call turn the stamp lands on the last tool_call, so exactly one
// message per turn carries the turn's usage.
func TestTurnUsageStampsLastToolCall(t *testing.T) {
	t.Parallel()

	provider := &loopProvider{
		emit: func(call int, _ llm.LLMRequest, events chan<- llm.LLMEvent) {
			if call == 1 {
				events <- llm.ToolCallStartEvent{CallID: "c1", ToolName: "echo", Args: echoArgs("ping")}
				events <- llm.ToolCallStartEvent{CallID: "c2", ToolName: "echo", Args: echoArgs("pong")}
				events <- llm.ToolCallEndEvent{CallID: "c1", ToolName: "echo", Args: echoArgs("ping")}
				events <- llm.ToolCallEndEvent{CallID: "c2", ToolName: "echo", Args: echoArgs("pong")}
				events <- llm.UsageEvent{InputTokens: 100, OutputTokens: 42}
				events <- llm.MessageEndEvent{}
				return
			}
			events <- llm.TextDeltaEvent{Delta: "done"}
			events <- llm.MessageEndEvent{}
		},
	}
	echo := NewTool(Tool[echoParams]{
		Name:        "echo",
		Description: "echo",
		Execute: func(ctx context.Context, p echoParams) (ToolResult, error) {
			return ToolResult{Content: "echoed:" + p.Value}, nil
		},
	})
	a, err := NewAgent(AgentConfig{
		Providers:    []llm.LLMProvider{provider},
		DefaultModel: "test/model",
		Tools:        []RegisteredTool{echo},
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	stream, err := a.Prompt(context.Background(), NewText("user", "go"), PromptOpts{})
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	_, result := drain(t, stream)
	if result.Err != nil {
		t.Fatalf("result.Err = %v, want nil", result.Err)
	}

	want := Usage{InputTokens: 100, OutputTokens: 42}
	var stampedCalls []string
	for _, m := range result.Messages {
		if m.Type != "tool_call" {
			continue
		}
		callID, _, _, _ := m.ToolCall()
		if got := m.Usage(); got != nil {
			if *got != want {
				t.Errorf("tool_call %s Usage() = %+v, want %+v", callID, got, want)
			}
			stampedCalls = append(stampedCalls, callID)
		}
	}
	if len(stampedCalls) != 1 || stampedCalls[0] != "c2" {
		t.Errorf("stamped tool calls = %v, want exactly [c2] (the turn's last assistant message)", stampedCalls)
	}
}

func TestTurnWithoutUsageReportLeavesMessagesUnstamped(t *testing.T) {
	t.Parallel()

	provider := &loopProvider{
		emit: func(call int, _ llm.LLMRequest, events chan<- llm.LLMEvent) {
			events <- llm.TextDeltaEvent{Delta: "answer"}
			events <- llm.MessageEndEvent{}
		},
	}
	a, err := NewAgent(AgentConfig{
		Providers:    []llm.LLMProvider{provider},
		DefaultModel: "test/model",
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	stream, err := a.Prompt(context.Background(), NewText("user", "go"), PromptOpts{})
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	_, result := drain(t, stream)
	if result.Err != nil {
		t.Fatalf("result.Err = %v, want nil", result.Err)
	}

	for _, m := range result.Messages {
		if got := m.Usage(); got != nil {
			t.Errorf("Usage() on %s = %+v, want nil (provider reported none)", m.Type, got)
		}
	}
}
