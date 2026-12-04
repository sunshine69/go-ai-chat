package main

import (
	"fmt"
	"os"
	"strings"
)

// ---------------------------------------------------------------------------
// Interrupted turn persistence
// ---------------------------------------------------------------------------

// interruptMarker is appended to a partial assistant answer so the model does
// not read an unfinished response as a final one on the next turn.
const interruptMarker = "\n\n[This answer was interrupted before it was complete. Do not treat it as final; continue from here if asked.]"

// interruptedAnswer builds the content of the assistant message that records a
// cut-off turn. Never returns an empty string — backends reject empty content.
func interruptedAnswer(content string) string {
	partial := strings.TrimRight(content, "\n\r")
	if partial == "" {
		return "[The model was interrupted before it produced any answer]" + interruptMarker
	}
	return partial + interruptMarker
}

// dropUnpairedToolTail removes a trailing assistant tool-call turn whose tool
// results never arrived (or only partially arrived), plus any orphan tool
// results. askAI stops mid tool-loop when a turn is cancelled, leaving a
// half-finished pair at the end of the working history; backends reject such
// payloads on the next request.
func dropUnpairedToolTail(msgs []Message) []Message {
	out := msgs
	for len(out) > 0 {
		last := out[len(out)-1]

		// Nothing follows an assistant turn that asked for tools → its results
		// are missing. Drop it.
		if last.Role == "assistant" && len(last.ToolCalls) > 0 {
			out = out[:len(out)-1]
			continue
		}

		i := len(out) - 1
		for i >= 0 && out[i].Role == "tool" {
			i--
		}
		tailTools := out[i+1:]
		if len(tailTools) == 0 {
			return out
		}

		if i < 0 || out[i].Role != "assistant" || len(out[i].ToolCalls) == 0 {
			// Tool results with no assistant tool_call turn in front of them.
			out = out[:i+1]
			continue
		}
		if len(tailTools) >= len(out[i].ToolCalls) {
			return out // complete tool-call turn + all of its results
		}
		// Results incomplete: drop both the tool-call turn and its results.
		out = out[:i]
	}
	return out
}

// commitInterruptedTurn keeps the work of a turn that was stopped half-way
// (Ctrl-C, or an error after the model already said something): the question
// stays in the history together with whatever answer and reasoning arrived, and
// the context is written to disk immediately so it survives a quit and resume.
//
// l_history is the working history askAI returned — it still ends with the user
// message it was given. persist is false in one-shot mode, where no context
// file is written.
func commitInterruptedTurn(history *[]Message, l_history []Message, content, thinking string, persist bool) {
	trimmed := dropUnpairedToolTail(l_history)
	answer := interruptedAnswer(content)
	reasoning := strings.TrimRight(thinking, "\n\r")

	*history = append(trimmed, Message{
		Role:     "assistant",
		Content:  answer,
		Thinking: reasoning,
	})

	note := "question + partial answer"
	if reasoning != "" {
		note += " + reasoning"
	}
	fmt.Fprintf(os.Stderr, "💾 Interrupted turn kept in the context (%d messages: %s).\n", len(*history), note)

	if persist {
		if err := saveHistoryOf(*history); err != nil {
			fmt.Fprintf(os.Stderr, "⚠️  Could not save history: %v\n", err)
		}
	}
}

// rollbackFailedTurn undoes a turn that produced nothing at all — the history
// goes back to exactly what it was before the question was appended, so a
// retry is clean instead of carrying a placeholder message.
//
// baseLen is len(*history) before the user message was added. l_history is a
// private copy askAI made of the same prefix, so slicing it to baseLen is safe.
func rollbackFailedTurn(history *[]Message, l_history []Message, baseLen int) {
	if baseLen < 0 || baseLen > len(l_history) {
		baseLen = len(l_history)
	}
	*history = dropUnpairedToolTail(l_history[:baseLen])
	fmt.Fprintln(os.Stderr, "↩️  Turn produced nothing — the question was not added to the context.")
}

// turnProducedSomething reports whether there is anything worth keeping from a
// failed turn. Cancellation by the user always counts as worth keeping — that
// is the whole point of commitInterruptedTurn.
func turnProducedSomething(content, thinking string, interrupted bool) bool {
	if interrupted {
		return true
	}
	return strings.TrimSpace(content) != "" || strings.TrimSpace(thinking) != ""
}
