package resolute

// EventStream is the shared return shape for an Agent prompt. It carries a
// stream of typed events on Events (closed by the sender when the prompt
// completes) and exactly one terminal PromptResult on Done. Callers must drain
// Events until closure, including on cancellation: delivery of turns, tool calls
// and whole messages is reliable and waits for a blocked consumer, while other
// events, such as deltas, may be dropped.
type EventStream struct {
	Events <-chan AgentEvent
	Done   <-chan PromptResult
}
