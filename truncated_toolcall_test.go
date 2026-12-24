package resolute

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dev-resolute/resolute-llm-go"
)

// TestToolArgsFlowFromEndEvent pins the openai-compat-shaped event contract:
// a provider that streams tool-call args incrementally emits ToolCallStartEvent
// with nil Args and the finalized call on ToolCallEndEvent. The agent must
// execute with the finalized args (before v0.9.0 it collected at the start
// event and openai-compat tools ran with nil args).
func TestToolArgsFlowFromEndEvent(t *testing.T) {
	t.Parallel()

	var gotArgs json.RawMessage
	provider := &loopProvider{emit: func(call int, req llm.LLMRequest, events chan<- llm.LLMEvent) {
		if call == 1 {
			events <- llm.ToolCallStartEvent{CallID: "c1", ToolName: "echo", Args: nil}
			events <- llm.ToolCallEndEvent{CallID: "c1", ToolName: "echo", Args: echoArgs("hi")}
			events <- llm.MessageEndEvent{StopReason: llm.StopReasonToolUse}
			return
		}
		events <- llm.TextDeltaEvent{Delta: "done"}
		events <- llm.MessageEndEvent{StopReason: llm.StopReasonStop}
	}}

	echo := NewTool(Tool[echoParams]{
		Name:        "echo",
		Description: "echo",
		Execute: func(ctx context.Context, p echoParams) (ToolResult, error) {
			gotArgs = echoArgs(p.Value)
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
	events, result := drain(t, stream)
	if result.Err != nil {
		t.Fatalf("result.Err = %v, want nil", result.Err)
	}

	wantArgs := echoArgs("hi")
	if string(gotArgs) != string(wantArgs) {
		t.Errorf("tool executed with args %s, want %s", gotArgs, wantArgs)
	}

	var sawStart bool
	for _, ev := range events {
		if tc, ok := ev.(ToolCallStartEvent); ok {
			sawStart = true
			if string(tc.Args) != string(wantArgs) {
				t.Errorf("agent-level ToolCallStartEvent.Args = %s, want %s", tc.Args, wantArgs)
			}
		}
	}
	if !sawStart {
		t.Fatal("no agent-level ToolCallStartEvent observed")
	}

	var sawTranscriptCall bool
	for _, m := range result.Messages {
		if m.Type != "tool_call" {
			continue
		}
		callID, toolName, args, ok := m.ToolCall()
		if !ok || callID != "c1" || toolName != "echo" {
			continue
		}
		sawTranscriptCall = true
		if string(args) != string(wantArgs) {
			t.Errorf("transcript tool_call args = %s, want %s", args, wantArgs)
		}
	}
	if !sawTranscriptCall {
		t.Fatalf("no tool_call transcript entry for c1/echo: %+v", result.Messages)
	}
}

// TestLengthTruncatedToolCallsFailWithoutExecuting ports upstream
// agent-loop.test.ts "should not execute tool calls from a length-truncated
// assistant message": a StopReasonLength message's calls are never executed;
// each gets a synthesized error result and the loop continues so the model
// can re-issue the call.
func TestLengthTruncatedToolCallsFailWithoutExecuting(t *testing.T) {
	t.Parallel()

	executed := 0
	provider := &loopProvider{emit: func(call int, req llm.LLMRequest, events chan<- llm.LLMEvent) {
		if call == 1 {
			events <- llm.ToolCallEndEvent{CallID: "c1", ToolName: "echo", Args: echoArgs("hel")}
			events <- llm.MessageEndEvent{StopReason: llm.StopReasonLength}
			return
		}
		events <- llm.TextDeltaEvent{Delta: "done"}
		events <- llm.MessageEndEvent{StopReason: llm.StopReasonStop}
	}}

	echo := NewTool(Tool[echoParams]{
		Name:        "echo",
		Description: "echo",
		Execute: func(ctx context.Context, p echoParams) (ToolResult, error) {
			executed++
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
	events, result := drain(t, stream)
	if result.Err != nil {
		t.Fatalf("result.Err = %v, want nil", result.Err)
	}

	if executed != 0 {
		t.Errorf("executed = %d, want 0 (truncated tool call must never run)", executed)
	}
	if got := provider.callCount(); got != 2 {
		t.Fatalf("provider called %d times, want 2 (loop must continue and re-prompt)", got)
	}

	wantMsg := `Tool call "echo" was not executed: the response hit the output token limit, so its arguments may be truncated. Re-issue the tool call with complete arguments.`
	req, ok := provider.requestForCall(2)
	if !ok {
		t.Fatal("no second request recorded")
	}
	if !requestHasToolResult(req, "c1", wantMsg) {
		t.Errorf("second LLM request did not carry the synthesized error tool_result for c1: %+v", req.Messages)
	}

	var sawStart, sawEnd bool
	for _, ev := range events {
		switch te := ev.(type) {
		case ToolCallStartEvent:
			if te.CallID == "c1" {
				sawStart = true
			}
		case ToolCallEndEvent:
			if te.CallID == "c1" {
				sawEnd = true
				if te.ToolName != "echo" {
					t.Errorf("ToolCallEndEvent.ToolName = %q, want %q", te.ToolName, "echo")
				}
				if !te.Result.IsError {
					t.Errorf("ToolCallEndEvent.Result.IsError = false, want true")
				}
				if te.Result.Content != wantMsg {
					t.Errorf("ToolCallEndEvent.Result.Content = %q, want %q", te.Result.Content, wantMsg)
				}
			}
		case ToolUpdateEvent:
			if te.CallID == "c1" {
				t.Error("observed ToolUpdateEvent for c1, want none (truncated call must never execute)")
			}
		}
	}
	if !sawStart {
		t.Fatal("no agent-level ToolCallStartEvent observed for c1")
	}
	if !sawEnd {
		t.Fatal("no agent-level ToolCallEndEvent observed for c1")
	}
}

// TestToolCallsWithBrokenArgumentsAreRefused covers providers that pass on
// arguments that aren't JSON, such as ones that were cut off. Only that call
// fails, and the model sees both the call and why it wasn't executed.
func TestToolCallsWithBrokenArgumentsAreRefused(t *testing.T) {
	t.Parallel()

	const refused = "tool call was not executed: its arguments are not valid JSON"
	const lengthStop = "the response hit the output token limit"
	tests := []struct {
		name       string
		args       string
		stopReason llm.StopReason
		wantResult string
		wantRuns   int
	}{
		{name: "cut off, no reason given", args: `{"value": "cu`, stopReason: llm.StopReasonToolUse, wantResult: refused, wantRuns: 1},
		{name: "cut off by the output limit", args: `{"value": "cu`, stopReason: llm.StopReasonLength, wantResult: lengthStop},
		{name: "not JSON at all", args: `value=cu`, stopReason: llm.StopReasonToolUse, wantResult: refused, wantRuns: 1},
		{name: "two values", args: `{"value":"a"}{"value":"b"}`, stopReason: llm.StopReasonToolUse, wantResult: refused, wantRuns: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// given a turn with a broken call beside a good one
			provider := &loopProvider{emit: func(call int, req llm.LLMRequest, events chan<- llm.LLMEvent) {
				if call == 1 {
					events <- llm.ToolCallEndEvent{CallID: "broken", ToolName: "echo", Args: json.RawMessage(tt.args)}
					events <- llm.ToolCallEndEvent{CallID: "good", ToolName: "echo", Args: echoArgs("hi")}
					events <- llm.MessageEndEvent{StopReason: tt.stopReason}
					return
				}
				events <- llm.TextDeltaEvent{Delta: "done"}
				events <- llm.MessageEndEvent{StopReason: llm.StopReasonStop}
			}}
			var ran atomic.Int32
			echo := NewDynamicTool("echo", "echo", json.RawMessage(`{"type":"object"}`),
				func(context.Context, string, json.RawMessage) (ToolResult, error) {
					ran.Add(1)
					return ToolResult{Content: "echoed"}, nil
				})
			a, err := NewAgent(AgentConfig{Providers: []llm.LLMProvider{provider}, DefaultModel: "test/model", Tools: []RegisteredTool{echo}})
			if err != nil {
				t.Fatalf("NewAgent: %v", err)
			}

			// when the Agent runs
			stream, err := a.Prompt(context.Background(), NewText("user", "go"), PromptOpts{})
			if err != nil {
				t.Fatalf("Prompt: %v", err)
			}
			events, result := drain(t, stream)
			if result.Err != nil {
				t.Fatalf("result.Err = %v, want nil", result.Err)
			}

			// then only the good call ran, if any may
			if got := int(ran.Load()); got != tt.wantRuns {
				t.Errorf("executed calls = %d, want %d", got, tt.wantRuns)
			}
			// and the events carry arguments that can be stored
			for _, ev := range events {
				if start, ok := ev.(ToolCallStartEvent); ok && !json.Valid(start.Args) {
					t.Errorf("ToolCallStartEvent.Args = %q, want valid JSON", start.Args)
				}
			}
			// and the model sees the call, and what came of it
			req, ok := provider.requestForCall(2)
			if !ok {
				t.Fatal("no second request recorded")
			}
			var sawCall, sawResult bool
			for _, m := range req.Messages {
				switch c := m.Content.(type) {
				case llm.ToolCallContent:
					if c.CallID == "broken" {
						sawCall = true
						if string(c.Args) != "{}" {
							t.Errorf("replayed arguments = %s, want {}", c.Args)
						}
					}
				case llm.ToolResultContent:
					if c.CallID == "broken" {
						sawResult = true
						if !c.IsError || !strings.Contains(c.Content, tt.wantResult) {
							t.Errorf("result = %q (error %v), want an error with %q", c.Content, c.IsError, tt.wantResult)
						}
					}
				}
			}
			if !sawCall || !sawResult {
				t.Errorf("second request has the call: %v, its result: %v, want both", sawCall, sawResult)
			}
		})
	}
}

// TestSlowConsumerGetsEveryMessageAndToolCall pins what a durable log is made
// of: a consumer that takes longer than the drop timeout for each event still
// gets every call, its one end, and the answer.
func TestSlowConsumerGetsEveryMessageAndToolCall(t *testing.T) {
	t.Parallel()

	// given a turn with good and refused calls, and hardly any buffer
	provider := &loopProvider{emit: func(call int, req llm.LLMRequest, events chan<- llm.LLMEvent) {
		if call == 1 {
			for i := range 4 {
				events <- llm.ToolCallEndEvent{CallID: fmt.Sprintf("good-%d", i), ToolName: "echo", Args: echoArgs("hi")}
				events <- llm.ToolCallEndEvent{CallID: fmt.Sprintf("broken-%d", i), ToolName: "echo", Args: json.RawMessage(`{"value": "cu`)}
			}
			events <- llm.MessageEndEvent{StopReason: llm.StopReasonToolUse}
			return
		}
		events <- llm.TextDeltaEvent{Delta: "done"}
		events <- llm.MessageEndEvent{StopReason: llm.StopReasonStop}
	}}
	echo := NewTool(Tool[echoParams]{Name: "echo", Description: "echo", Execute: func(context.Context, echoParams) (ToolResult, error) {
		return ToolResult{Content: "echoed"}, nil
	}})
	a, err := NewAgent(AgentConfig{Providers: []llm.LLMProvider{provider}, DefaultModel: "test/model", Tools: []RegisteredTool{echo}, EventBufferSize: 1})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	// when its events are read slowly
	stream, err := a.Prompt(context.Background(), NewText("user", "go"), PromptOpts{})
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	started, ended := map[string]int{}, map[string]int{}
	var answers int
	for ev := range stream.Events {
		time.Sleep(130 * time.Millisecond)
		switch e := ev.(type) {
		case ToolCallStartEvent:
			started[e.CallID]++
		case ToolCallEndEvent:
			ended[e.CallID]++
		case ToolErrorEvent:
			ended[e.CallID]++
		case MessageEndEvent:
			if e.Message.Text() == "done" {
				answers++
			}
		}
	}

	// then nothing is missing, and nothing came twice
	for i := range 4 {
		for _, id := range []string{fmt.Sprintf("good-%d", i), fmt.Sprintf("broken-%d", i)} {
			if started[id] != 1 || ended[id] != 1 {
				t.Errorf("%s started %d times and ended %d times, want once each", id, started[id], ended[id])
			}
		}
	}
	if answers != 1 {
		t.Errorf("answers = %d, want 1", answers)
	}
}

// Empty arguments mean none, however a provider spells that.
func TestEmptyToolArgumentsKeepTheCall(t *testing.T) {
	t.Parallel()

	provider := &loopProvider{emit: func(call int, req llm.LLMRequest, events chan<- llm.LLMEvent) {
		if call == 1 {
			events <- llm.ToolCallEndEvent{CallID: "c1", ToolName: "now", Args: json.RawMessage{}}
			events <- llm.MessageEndEvent{StopReason: llm.StopReasonToolUse}
			return
		}
		events <- llm.TextDeltaEvent{Delta: "done"}
		events <- llm.MessageEndEvent{StopReason: llm.StopReasonStop}
	}}
	now := NewDynamicTool("now", "now", json.RawMessage(`{"type":"object"}`),
		func(context.Context, string, json.RawMessage) (ToolResult, error) {
			return ToolResult{Content: "noon"}, nil
		})
	a, err := NewAgent(AgentConfig{Providers: []llm.LLMProvider{provider}, DefaultModel: "test/model", Tools: []RegisteredTool{now}})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	stream, err := a.Prompt(context.Background(), NewText("user", "go"), PromptOpts{})
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	_, result := drain(t, stream)

	var calls int
	for _, m := range result.Messages {
		if id, _, _, ok := m.ToolCall(); ok && id == "c1" {
			calls++
		}
	}
	if calls != 1 {
		t.Errorf("transcript has the call %d times, want once", calls)
	}
}
