package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// Sentinel errors for context overflow. askAI reacts to these by trimming
// the context and retrying the request.
var (
	errContextExceeded = errors.New("CONTEXT SIZE EXCEEDED")  // backend rejected the prompt as too big
	errOutputTruncated = errors.New("OUTPUT TRUNCATED")       // backend stopped on its OUTPUT cap (finish_reason=length)
	errStreamCutoff    = errors.New("STREAM CUTOFF DETECTED") // stream produced nothing usable / died mid-flight
)

// errOutputCapHit is the specific, COMMON case of errOutputTruncated: the
// backend simply used up max_tokens. It is NOT a context-full signal.
//
// max_tokens == ContextLimit is one knob on purpose, so a long answer that
// needs the whole budget ends with finish_reason="length" and, with hidden
// reasoning, can end with ZERO visible content. Treating that as "the context
// is full" was the offload runaway loop:
//
//	watchdog: "output truncated (context nearly full)"
//	  → askAI needTrimCtx → offload rebuild of a 982-token window (budget 2500)
//	  → the summary sub-call hits the same output cap → no summary → fallback
//	  → resend the same oversized ANSWER → capped again → loop (minutes each)
//
// askAI now separates the two: errOutputCapHit nudges the model to keep the
// answer shorter and NEVER touches the context; only a real overflow
// (errContextExceeded) or a truncation on an actually-full window compresses.
var errOutputCapHit = fmt.Errorf("%w: output cap", errOutputTruncated)

// isOutputCapHit reports whether err is the "the model ran out of max_tokens"
// case rather than a genuine context overflow.
func isOutputCapHit(err error) bool { return errors.Is(err, errOutputCapHit) }

// errMalformedToolCall builds the "MALFORMED TOOL CALL" error with a concrete
// reason appended, so the askAI nudge can tell the model exactly which call
// failed and why instead of a generic warning.
func errMalformedToolCall(reason string) error {
	return fmt.Errorf("MALFORMED TOOL CALL: %s", reason)
}

// dropLeadingToolMsgs drops leading tool-result messages whose matching
// assistant tool_call message was not preserved (e.g. it was summarised
// away). Orphan tool messages make the API reject the whole payload.
func dropLeadingToolMsgs(msgs []Message) []Message {
	quiet := trimQuietOrphanWarnings
	i := 0
	for i < len(msgs) && msgs[i].Role == "tool" {
		i++
	}
	if i == 0 {
		return msgs
	}
	if !quiet {
		fmt.Fprintf(os.Stderr, "⚠️  Dropping %d orphan tool-result message(s) at the head of the kept context\n", i)
	}
	// Never empty the list: the API rejects an empty messages list. When the
	// whole slice is orphan tool results (a degenerate history — e.g. one
	// oversized tool result with no system head), keeping the first message
	// beats sending nothing; the endpoint-parse recovery path in askAI
	// repairs the shape on the next attempt.
	if i >= len(msgs) {
		return msgs[:1]
	}
	return msgs[i:]
}

// trimQuietOrphanWarnings is set while a trim loop runs so the drop loop does
// not print the same orphan warning once per dropped unit.
var trimQuietOrphanWarnings bool

// trimBudget returns the compression budget: the largest estimated context
// size that may sit in the working history before the next request compresses.
// ContextLimit (the single /ctx set setting) is the budget; 0 means
// trimming disabled (/ctx off).
func trimBudget(config Config) int {
	return config.ContextLimit
}

// trimTarget is the size trimContext compresses to. It is HALF the budget
// (ContextLimit): the budget is the point at which compression STARTs, so
// compressing all the way down TO the budget leaves no headroom — a single
// large tool result or turn can re-blow the limit immediately after. With the
// target at budget/2, compression always lands well under the max and the
// next turns have room before the next trim fires.
//
// With no budget the caller never proactively trims; only the reactive
// backend-overflow path can reach trimContext, and it aims for ~60% of the
// current size (see trimContext).
func trimTarget(config Config) int {
	return config.ContextLimit / 2
}

// shouldTrim decides whether the context is compressed before the next
// request. Two rules:
//
//  1. Mid tool-call loop (foundAndExecToolCall): the context may burst up to
//     2× the budget before compressing — the model is allowed to carry
//     complete tool results within one turn.
//  2. Otherwise (start of a turn / between turns): size >= budget
//     (ContextLimit) → compress to the budget.
//
// ContextLimit == 0 disables proactive trimming entirely (/ctx off). The
// newest safePairs (5) user/assistant pairs are always protected — that
// guarantee lives in trimContext, not here.
func shouldTrim(config Config, estTokens int, foundAndExecToolCall bool) bool {
	budget := trimBudget(config)
	if budget <= 0 {
		return false // trimming disabled
	}
	ceiling := budget
	if foundAndExecToolCall {
		// Burst allowance within one tool-call turn: up to 2× the budget.
		ceiling = 2 * budget
	}
	return estTokens >= ceiling
}

// askAIReturn is the single exit point of the askAI tool loop. It reconciles
// the offload one-shot state with the window about to be handed to the caller
// BEFORE the caller's end-of-turn compression runs — without it, main.go's
// shouldTrim → trimContext check would spend a second summarize on a window
// that was just rebuilt (see offload_oneshot.go).
func askAIReturn(content, thinking string, workingMsgs []Message, err error) (string, string, []Message, error) {
	return content, thinking, workingMsgs, err
}

// askAI — streams the response; if MCP is active, injects tools and handles
// tool_calls returned by the model in a loop until the model gives a final answer.
// This is one user -> model turn, which may contain multiple model -> tool -> model sub-turns.
func askAI(ctx context.Context, config Config, msgs []Message, nonInteractive bool) (string, string, []Message, error) {
	// A new turn gets a fresh offload one-shot: this turn MAY ask the model to
	// summarize once. (The window askAI hands back is reconciled by
	// syncOffloadSession before the caller compresses or persists it, and
	// beginOffloadTurn re-opens the slot for the NEXT turn.)
	beginOffloadTurn()
	// Build a local copy of history for the tool loop — we extend it as we call tools
	workingMsgs := make([]Message, len(msgs))
	copy(workingMsgs, msgs)
	var accumulatedContent strings.Builder
	var accumulatedThinking strings.Builder
	foundAndExecToolCall := false
	repeatedPatternCount = 0
	// Retry budget for the error-recovery paths below. Each recoverable
	// error class may nudge the model and retry a bounded number of times
	// per turn; past the budget we accept the failure and return the error
	// instead of spinning forever.
	retryBudget := 6
	trimRetries := 0
	// pendingOffloadInstruction is true between appending the [CONTEXT
	// OFFLOAD] summarize instruction and the turn that answers it. When that
	// turn ends with NO tool call (the model replied with text instead of
	// calling save_context_summary), the no-tool-call exit forces the window
	// rebuild from the text — otherwise the instruction would linger in the
	// history and the next iteration would append ANOTHER one and resend the
	// still over-budget context: the repeated-nudge infinite loop.
	pendingOffloadInstruction := false
	// Offload is ONE-SHOT PER WINDOW, not per askAI call: the summarize request
	// is spent at most once, and everything after it is done by creating the
	// context, MEASURING it and cutting it deterministically (fold into the
	// existing summary, drop middle pairs, truncate) — never by asking the
	// model again.
	//
	// The state lives in offloadSess (offload_oneshot.go) rather than in locals
	// because the turn does not end here: main.go re-checks the window the
	// moment askAI returns (end-of-turn compression → trimContext →
	// offloadContext) and a local counter cannot see that second pass. See
	// offload_oneshot.go for the full story.
	//
	// Without the rule the loop is: rebuild → model mimics the tool call (or a
	// fresh instruction is appended) → rebuild → … forever.
	// Looping tools calls within 1 turn: if the model returns a tool_call, we execute it and feed the result back to the model until it returns a final answer (no tool calls).
	// We also detect and handle various failure modes (stall, cutoff, thinking loops) and nudge the model to continue or change its approach by crafting a user message that tells it to continue or change its thinking.
	for {
		var _trimContext = func() {
			// Report the budget from the single knob: ContextLimit (/ctx set).
			fmt.Fprintf(os.Stderr, "📊 Context size: ~%d tokens (compress at budget: %d, target: <%d). Start triming context ... ",
				estimateTokens(workingMsgs), trimBudget(config), trimTarget(config))
			workingMsgs = trimContext(ctx, config, workingMsgs)
			fmt.Fprintln(os.Stderr, "done")
		}
		currentEstToken := contextSize(workingMsgs)

		// Proactive trim: at the budget (or the 2× burst ceiling mid
		// tool-call). With ContextLimit == 0 proactive trimming is off;
		// backend-reported overflow is still handled reactively below.
		if offloadArmed(config) {
			// Offload mode REPLACES the in-band compression entirely. At the
			// budget we do NOT run trimContext's summarize-the-middle path:
			// instead we append the summarize instruction to the LIVE context
			// and let this very turn answer with save_context_summary. The
			// prompt grows by only a few tokens, so llama.cpp keeps its
			// prefix cache — no first extra prefill just to produce a summary
			// from a rewritten history. After the tool call lands,
			// rebuildOffloadWindow swaps the whole conversation for the
			// rebuilt window (system head + summary + last pairs, capped at
			// half the budget) in place; the loop then continues and the
			// rebuilt context is prefilled exactly ONCE, carrying the user's
			// real (last) question — which survives the rebuild verbatim.
			//
			// ONE-SHOT RULE: the model is asked to summarize AT MOST ONCE for
			// the current window. After the single offload rebuild, any
			// remaining overage is compressed DETERMINISTICALLY (create the
			// context, measure it, fold into the existing summary / drop middle
			// pairs / truncate oversized messages) — never with another
			// instruction round-trip.
			if currentEstToken >= trimBudget(config) {
				if offloadAlreadyOffloaded() {
					// The window has already been offloaded (this turn, or the
					// end-of-turn compression of a previous turn) and it is
					// STILL over budget (fat tail, giant summary). Ask nothing
					// of the model: compress in place against the same target
					// and continue. Bounded: shrinkOffloadWindow protects the
					// newest user-anchored pair over the target by design, so
					// repeated non-convergence means the live exchange alone is
					// oversized — then fall back to the deterministic in-band
					// compression (offload disarmed in a cloned config) once,
					// and if THAT cannot converge either, send as-is and let
					// the backend-overflow path react. Never append another
					// summarize instruction: that is the infinite loop.
					if offloadCompressBudgetExhausted() {
						fmt.Fprintf(os.Stderr, "📊 Offload mode: still ~%d tokens ≥ budget %d after %d in-place compressions — deterministic fallback ...\n",
							currentEstToken, trimBudget(config), offloadSess.compressTries)
						innerCfg := config
						innerCfg.OffloadContext = false
						workingMsgs = trimContext(ctx, innerCfg, workingMsgs)
						if contextSize(workingMsgs) >= trimBudget(config) {
							fmt.Fprintf(os.Stderr, "📊 Offload mode: ~%d tokens still ≥ budget %d — sending as-is (backend overflow path will react)\n",
								contextSize(workingMsgs), trimBudget(config))
						}
					} else {
						workingMsgs = compressOffloadWindowInPlace(ctx, config, workingMsgs,
							fmt.Sprintf("~%d tokens ≥ budget %d — already offloaded", currentEstToken, trimBudget(config)))
					}
					continue
				}
				// No rebuild has happened yet this turn. One instruction at a
				// time: if an unanswered instruction already sits in the
				// history (this loop re-entered with the context still over
				// budget — the previous answer was text, the turn was
				// interrupted, or the model ignored it), do NOT append a
				// second one. Piled-up instructions are pure noise the model
				// reads as "another summarize request" and may try to answer
				// BOTH. Instead, force the rebuild NOW from whatever summary
				// we have (captured tool argument, or the model's plain-text
				// answer to the pending instruction) — the window shrinks and
				// the loop continues with the real task.
				if hasPendingOffloadInstruction(workingMsgs) {
					fmt.Fprintf(os.Stderr, "📊 Offload mode: ~%d tokens ≥ budget %d — instruction already pending; rebuilding window in-place ...\n",
						currentEstToken, trimBudget(config))
					summary := lastOffloadAnswerText(workingMsgs)
					if summary == "" {
						summary = capturedOffloadSummary
					}
					workingMsgs = rebuildOffloadWindow(ctx, config, workingMsgs, summary)
					noteOffloadRebuild(true)
					pendingOffloadInstruction = false
					capturedOffloadSummary = ""
					capturedOffloadPath = ""
					continue
				}
				fmt.Fprintf(os.Stderr, "📊 Offload mode: ~%d tokens ≥ budget %d — asking the model to summarize in-place (once) ...\n",
					currentEstToken, trimBudget(config))
				workingMsgs = append(workingMsgs, Message{Role: "user", Content: offloadInstruction(offloadSummaryBudget(config, workingMsgs))})
				// Mark the instruction as pending so the no-tool-call exit
				// below can FORCE the window rebuild. Without this, a model
				// that answered the [CONTEXT OFFLOAD] instruction with plain
				// text (no save_context_summary call) would just exit the
				// turn; the next iteration would append ANOTHER instruction
				// to the still over-budget history and resend it — the
				// repeated-nudge infinite loop.
				pendingOffloadInstruction = true
			}
		} else if shouldTrim(config, currentEstToken, foundAndExecToolCall) {
			_trimContext()
		}
		// Timestamp each AI model turn so the user can see how long each
		// round-trip took (thinking → response → tool execution → response).
		log.Printf("━━━ AI turn start ━━━")

		// The internal save_context_summary tool is ALWAYS advertised, whether
		// offload is armed or not. Previously it was only advertised inside the
		// dedicated offload sub-call, so on live turns the model saw the
		// [CONTEXT OFFLOAD] instruction naming a tool that was not in its list
		// and improvised with create_new_file. The tool-execution loop
		// intercepts the call by name in every mode (armed → rebuild in place;
		// disarmed → capture and return "ok: summary captured").
		content, thinking, toolCalls, err := streamOnce(ctx, config, workingMsgs, false, offloadToolDef())

		// If streamOnce failed with a recoverable error (nudge-loop, cutoff…)
		// we still want a final timestamp on the last turn it produced.
		finalizeTurn := func() { log.Printf("━━━ AI turn end   ━━━") }

		var collectContentAndThink = func() {
			// Always gather whatever text it managed to output
			if content != "" {
				accumulatedContent.WriteString(content)
			}
			if thinking != "" {
				accumulatedThinking.WriteString(thinking)
			}
		}
		var remindAiFunc = func(msg string) {
			collectContentAndThink()
			finalizeTurn()
			// Preserve whatever partial output the failed turn produced. An
			// empty assistant message is legal but useless — skip it so the
			// nudge lands right after the last real message.
			if content != "" {
				workingMsgs = append(workingMsgs, Message{
					Role:    "assistant",
					Content: content,
				})
			} else if thinking != "" {
				workingMsgs = append(workingMsgs, Message{
					Role:    "assistant",
					Content: thinking,
				})
			}
			// Add a firm nudge telling it to execute step 1 immediately
			workingMsgs = append(workingMsgs, Message{
				Role:    "user",
				Content: msg,
			})
		}
		if err != nil {
			// Classify BEFORE stringifying: the endpoint-parse class is tagged
			// (wrapped) by streamOnce so the switch below can react to it
			// without pattern-matching the server's error text.
			errClass := ""
			if errors.Is(err, errEndpointParse) {
				errClass = "ENDPOINT PARSE ERROR"
			} else if errors.Is(err, errUnsupportedToolCall) {
				errClass = "UNSUPPORTED TOOL CALL"
			} else if errors.Is(err, errStreamCutoff) {
				// streamOnce tags its empty-stream cutoff with the sentinel.
				// Without this arm the error fell through to default: and the
				// turn died with "Error: STREAM CUTOFF DETECTED" instead of
				// reaching the nudge-and-continue case below.
				errClass = "STREAM CUTOFF DETECTED"
			}
			errMsg := err.Error()
			// Fallback: some streamOnce failure classes are returned as plain
			// fmt.Errorf text ("AI HAS BECOME MENTAL") with no sentinel. Map
			// them by message so they still reach their retry cases.
			if errClass == "" {
				switch {
				case strings.Contains(errMsg, "STREAM CUTOFF DETECTED"):
					errClass = "STREAM CUTOFF DETECTED"
				case strings.Contains(errMsg, "AI HAS BECOME MENTAL"):
					errClass = "AI HAS BECOME MENTAL"
				case strings.Contains(errMsg, "AI HAS STUCK LOOP"):
					errClass = "AI HAS STUCK LOOP"
				case strings.HasPrefix(errMsg, "MALFORMED TOOL CALL"):
					errClass = "MALFORMED TOOL CALL"
				case strings.Contains(errMsg, "Cannot continue an assistant message that contains tool calls"):
					// Dangling assistant tool-call turn (400): a history ends
					// with an assistant tool_call message whose results are
					// missing — repaired below via repairTailToolPairing.
					errClass = "DANGLING TOOL CALL"
				}
			}
			// "Stream stalled mid-generation" covers transport-level deaths
			// (sudden EOF, connection reset) in addition to the watchdog's
			// errStreamStalled: bytes simply stopped arriving. It shares the
			// nudge-and-continue recovery of the stall class so a flaky
			// connection retries instead of terminating the turn.
			isTransportDeath := strings.Contains(errMsg, "AI STREAM STALLED") ||
				strings.Contains(errMsg, "unexpected EOF") ||
				strings.Contains(errMsg, "connection reset by peer") ||
				strings.Contains(errMsg, "broken pipe")
			if isTransportDeath {
				errClass = "AI STREAM STALLED"
			}
			// finish_reason="length" alone does NOT mean the context is full:
			// max_tokens == ContextLimit is one knob by design, so a long answer
			// hits the OUTPUT cap with a half-empty window. Only a genuine
			// overflow (backend rejected the prompt) — or a cap hit on a window
			// that really is at the budget — justifies compressing.
			outputCapOnly := isOutputCapHit(err) &&
				!errors.Is(err, errContextExceeded) &&
				!strings.Contains(errMsg, "prompt is too long") &&
				!strings.Contains(errMsg, "context_length_exceeded")
			// A genuine OVERFLOW signal: the backend itself rejected the prompt
			// as too big. Only this class (and an output-cap hit on a window
			// that really is at the budget) means "compress the context".
			backendOverflow := errors.Is(err, errContextExceeded) ||
				strings.Contains(errMsg, "prompt is too long") ||
				strings.Contains(errMsg, "context_length_exceeded") ||
				strings.Contains(errMsg, "exceeds the available context size") ||
				strings.Contains(errMsg, "exceed_context_size")
			// max_tokens == ContextLimit is one knob by design, so the model
			// running out of OUTPUT room (finish_reason=length) is routine and
			// says nothing about the context. It only justifies compressing when
			// the window is genuinely at the budget; otherwise it is answered
			// with a "be concise" nudge below. Treating it as overflow is what
			// fired the offload machine at a 982-token window with a 2500
			// budget and looped for minutes per round.
			windowFull := trimBudget(config) > 0 && contextSize(workingMsgs) >= trimBudget(config)
			needTrimCtx := backendOverflow || (isOutputCapHit(err) && windowFull)
			fmt.Fprintf(os.Stderr, "\n> ⚠️  [DEBUG] Stream error: %s - Need trim context: %t\n", errMsg, needTrimCtx)
			// needTrimCtx = needTrimCtx || (strings.Contains(errMsg, "exceed_context_size") || strings.Contains(errMsg, "exceeds the available context size"))
			if ctx.Err() == nil || needTrimCtx {
				fmt.Fprintf(os.Stderr, "\n> ⚠️  [DEBUG] Get inside. ctx.Err: %v\n", ctx.Err())
				if outputCapOnly && !windowFull {
					// The model filled max_tokens with an answer (or hidden
					// reasoning) that did not finish. The context is fine —
					// tell it to be brief and let it continue. Never compress,
					// never offload, never summarize: nothing is wrong with the
					// window. Bounded like every other nudge class.
					if retryBudget <= 0 {
						fmt.Fprintf(os.Stderr, "\n> ❌ Output-cap retries exhausted (%d) — accepting the truncated answer.\n", retryBudget)
						finalizeTurn()
						return askAIReturn(accumulatedContent.String()+content, accumulatedThinking.String()+thinking, workingMsgs, nil)
					}
					retryBudget--
					fmt.Fprintln(os.Stderr, fmt.Sprintf("> 📏 [Nudge] Answer hit the output cap (max_tokens=%d) — continuing with a shorter answer. Context is fine (~%d tokens of %d).",
						config.MaxTokens, contextSize(workingMsgs), trimBudget(config)))
					remindAiFunc(fmt.Sprintf("Your previous answer was cut off because it exceeded the output limit of %d tokens. The conversation context is NOT full — do not summarize it. Reply with a CONCISE answer that fits well within the limit, and finish it completely.", config.MaxTokens))
					continue
				}
				if needTrimCtx {
					// Context overflow: the request was too big for the backend.
					// Trim and retry — bounded by retryBudget, and only while we
					// haven't accumulated a final answer yet.
					if trimRetries >= retryBudget {
						fmt.Fprintf(os.Stderr, "\n> ❌ Context trim retry budget exhausted (%d) — giving up on this turn.\n", retryBudget)
						finalizeTurn()
						return askAIReturn(accumulatedContent.String()+content, accumulatedThinking.String()+thinking, workingMsgs, err)
					}
					trimRetries++
					fmt.Fprintln(os.Stderr, "\n> 🔁 [System Nudge]: Backend rejected the request as over its context — compressing and resending...")
					if offloadArmed(config) && windowFull {
						// The window really is at the budget, so the backend's
						// overflow report is about OUR context. Offloading here
						// is legitimate. (The !windowFull case is handled above
						// as an output-cap nudge, and a backend overflow that
						// contradicts our own measurement falls through to the
						// deterministic compression below.)
						// Offload mode: the backend reported overflow even though
						// the proactive budget check already ran the in-place
						// summarization turn. Two ways the summary can be missing
						// here: the model never called the internal tool (no
						// capture), or — the common infinite-loop case — the
						// model answered the [CONTEXT OFFLOAD] instruction with
						// TEXT instead of a tool call, the no-tool-call exit
						// returned the turn, the next loop iteration re-appended
						// ANOTHER instruction, and the overflowed history just
						// got sent again. Break the cycle: rebuild the window
						// NOW from whatever summary we have — tool-captured
						// copy, the failed turn's partial content, or the
						// structured fallback inside rebuildOffloadWindow.
						if capturedOffloadSummary == "" && strings.TrimSpace(content) != "" {
							// The turn died before the assistant message was
							// appended; the model's text summary is the best
							// material we have — use it.
							capturedOffloadSummary = content
						}
						if offloadAlreadyOffloaded() {
							// One-shot rule: the window has already been
							// offloaded. A SECOND summarize round-trip here
							// (offloadContext runs a dedicated model call) is
							// what produced the endless overflow→rebuild
							// cycles. The window already carries a summary —
							// compress it in place, deterministically.
							workingMsgs = compressOffloadWindowInPlace(ctx, config, workingMsgs,
								fmt.Sprintf("overflow, but already offloaded (~%d tokens)", estimateTokens(workingMsgs)))
							continue
						}
						fmt.Fprintf(os.Stderr, "📊 Offload mode: rebuilding context in-place (~%d tokens)... ", estimateTokens(workingMsgs))
						workingMsgs = offloadContext(ctx, config, workingMsgs)
						// offloadContext already records the one-shot and
						// syncs the session; the sync here covers a rebuild
						// that produced no summary message (deterministic
						// fallback on an empty history) so the slot is spent
						// either way.
						noteOffloadRebuild(true)
						fmt.Fprintln(os.Stderr, "done")
						continue
					}
					// The backend reported overflow: compress and retry. The
					// trim below runs unconditionally on this signal — the
					// proactive budget check does not apply here.
					before := fmt.Sprintf("%v", workingMsgs)
					_trimContext()
					if fmt.Sprintf("%v", workingMsgs) == before {
						// Compression changed NOTHING — the window is not what
						// the backend thinks is too big (measured under budget,
						// or nothing left worth cutting). Resending the same
						// bytes is the infinite loop: give up on this turn
						// instead of spinning.
						fmt.Fprintf(os.Stderr, "\n> ❌ Compression made no change (~%d tokens, budget %d) — the window is not over budget. Ending turn instead of resending.\n",
							contextSize(workingMsgs), trimBudget(config))
						finalizeTurn()
						return askAIReturn(accumulatedContent.String()+content, accumulatedThinking.String()+thinking, workingMsgs, err)
					}
					remindAiFunc("Your context size is nearly full causing instability. Carefull when reading large files or thinking for too long. Need more action. Continue.")
					continue
				}
				// All other recoverable error classes share the retry budget so
				// a model that keeps producing the same failure cannot spin here
				// forever.
				if retryBudget <= 0 {
					fmt.Fprintf(os.Stderr, "\n> ❌ Retry budget exhausted — giving up on this turn.\n")
					finalizeTurn()
					return askAIReturn(accumulatedContent.String()+content, accumulatedThinking.String()+thinking, workingMsgs, err)
				}
				retryBudget--
				switch errClass {
				case "MALFORMED TOOL CALL":
					// Carry the streamOnce diagnostic (which call failed and
					// why) into the nudge so the model can fix the exact
					// mistake instead of guessing from a generic warning.
					remindAiFunc(fmt.Sprintf("MALFORMED TOOL CALL: %s. Carefull — re-emit the tool call correctly with a valid function name and valid JSON arguments. Continue", strings.TrimPrefix(errMsg, "MALFORMED TOOL CALL")))
					continue
				case "STREAM CUTOFF DETECTED", "AI HAS BECOME MENTAL":
					remindAiFunc("continue. If completed replied with string 'Task completed'")
					continue
				case "AI STREAM STALLED":
					// (reached via errStreamStalled; transport deaths above take
					// the trim path, which also nudges and continues)
					// Mid-generation hang (no bytes for stallTimeout) — the connection
					// has already been force-closed by streamOnce's watchdog. Nudge the
					// model to resume from where it left off rather than restart.
					fmt.Fprintln(os.Stderr, "\n> 🔁 [System Nudge]: Stream stalled mid-generation — reconnecting and resuming...")
					remindAiFunc("Your previous response stalled mid-generation and the connection was cut. Resume exactly from where you left off — do not repeat what you already said and do not restart the task. If it was already complete, reply 'Task completed'.")
					continue
				case "AI HAS STUCK LOOP":
					if repeatedPatternCount > config.MaxRepeatPattern {
						repeatedPatternCount = 0
						remindAiFunc("continue. You got into thinking LOOP. Get it out and TRY something else!")
					}
					continue
				case "ENDPOINT PARSE ERROR":
					// The endpoint rejected OUR OWN history: a tool call we
					// stored earlier (echoed back by the model's chat template)
					// contains raw control bytes inside a JSON string literal
					// that llama-server's strict parser refuses. Reactive fix
					// (zero overhead on clean turns): sanitize the working
					// history now — it's cheap and happens only after the
					// server proved it was needed — nudge, and continue.
					fmt.Fprintln(os.Stderr, "\n> 🔁 [System Nudge]: Endpoint rejected tool-call arguments in our history — sanitizing and resending...")
					st := newCharStats()
					workingMsgs = sanitizeMessagesForEndpoint(workingMsgs, st)
					// The charset pass only rewrites string VALUES. An empty
					// tool_call_id or missing type tag in a stored tool call
					// is a structural problem the same strict parser also
					// rejects — run the shape repair too, and treat EITHER
					// pass making a change as a successful repair round.
					preRepair := fmt.Sprintf("%v", workingMsgs)
					workingMsgs = repairToolCallsForEndpoint(workingMsgs)
					structuralChanged := fmt.Sprintf("%v", workingMsgs) != preRepair
					if st.total() > 0 || structuralChanged {
						charsetLog("llama-endpoint", "history", st)
						remindAiFunc("continue. If completed replied with string 'Task completed'")
						continue
					}
					// Nothing in what WE hold was repairable — the poison is
					// outside our copy of the history (or in a form we can't
					// see). A blind nudge would just get rejected again; fail
					// loudly instead of spinning.
					fmt.Fprintf(os.Stderr, "\n> ❌ Endpoint rejected history but nothing in it was repairable — giving up on this turn.\n")
					finalizeTurn()
					return askAIReturn(accumulatedContent.String()+content, accumulatedThinking.String()+thinking, workingMsgs, err)
				case "UNSUPPORTED TOOL CALL":
					// llama-server rejected the SHAPE of a stored tool call
					// ("Unsupported tool call type: {...}" with id/type
					// empty strings — the model's own deltas arrived without
					// them). The charset pass cannot fix a missing type tag,
					// so normalize the structure instead, then resend.
					fmt.Fprintln(os.Stderr, "\n> 🔁 [System Nudge]: Endpoint rejected tool-call structure in our history — repairing and resending...")
					workingMsgs = repairToolCallsForEndpoint(workingMsgs)
					remindAiFunc("continue. If completed replied with string 'Task completed'")
					continue
				case "DANGLING TOOL CALL":
					// Dangling assistant tool-call turn: llama-server 400s with
					// "Cannot continue an assistant message that contains tool
					// calls." when a history ends (or resumes) with an assistant
					// tool_call message whose results are missing. The offload
					// rebuild used to produce exactly this — the live
					// save_context_summary turn rode into the kept tail with its
					// tool call unanswered. repairTailToolPairing strips the
					// unanswered calls (keeping any text) and folds orphan tool
					// results into user messages; nudge and resend.
					fmt.Fprintln(os.Stderr, "\n> 🔁 [System Nudge]: Dangling assistant tool-call turn in history — repairing pairing and resending...")
					before := fmt.Sprintf("%v", workingMsgs)
					workingMsgs = repairTailToolPairing(workingMsgs)
					if fmt.Sprintf("%v", workingMsgs) == before {
						// Nothing repairable (e.g. the poison is the LAST
						// assistant message and it carries text): truncate the
						// trailing assistant turn so the resend is valid.
						for len(workingMsgs) > 0 && workingMsgs[len(workingMsgs)-1].Role == "assistant" {
							workingMsgs = workingMsgs[:len(workingMsgs)-1]
						}
					}
					remindAiFunc("Your previous response ended mid tool-call and the tool results were lost. Continue the task from where you left off. If completed replied with string 'Task completed'")
					continue
				default:
					fmt.Fprintf(os.Stderr, "\n> 🔁 [WARN] Does it match any of the case. errMsg: '%s'\n", errMsg)
					finalizeTurn()
					return askAIReturn(accumulatedContent.String()+content, accumulatedThinking.String()+thinking, workingMsgs, err)
				}
			} else {
				fmt.Fprintf(os.Stderr, "\n> ⚠️  [DEBUG] Context canceled by user/system: %v\n", ctx.Err())
			}
			finalizeTurn()
			return askAIReturn(accumulatedContent.String()+content, accumulatedThinking.String()+thinking, workingMsgs, err)
		}
		collectContentAndThink()
		// If AI chose to "stop" naturally, but left you with ZERO tools and ZERO text. No error return
		// after doing a bunch of thinking, it's being lazy. Wake it up!
		// sentences, _ := getSentencesAtPosition(content, "-2,-1")
		if !config.AutoNudgeDisabled && len(toolCalls) == 0 && !strings.Contains(content, "Task completed") && strings.Contains(content, "</think>") {
			fmt.Fprintln(os.Stderr, "\n> ⚡ [System Nudge]: LOOP - Forcing execution in 5 secs...")
			time.Sleep(5 * time.Second)
			remindAiFunc("You need to STOP and CHANGE thought to get out of loop. START action.")
			continue
		}
		// Thinking loop
		if !config.AutoNudgeDisabled && randomSentenceCount > config.MaxRepeatPattern {
			fmt.Fprintf(os.Stderr, "\n> ⚡ [System Nudge]: Repeated one sentence %s. Forcing execution in 5 secs...\n", randomSentence)
			randomSentence = ""
			randomSentenceCount = 0
			time.Sleep(5 * time.Second)
			remindAiFunc("You repeat loop. GET OUT OF LOOP, TRYING SOMETHING ELSE.")
			continue
		}

		// content too short (less than 3 lines ~ 300) is also a sign of drop
		if !config.AutoNudgeDisabled && ctx.Err() == nil && !strings.Contains(content, "Task completed") && !strings.Contains(content, "has been successfully") && len(toolCalls) == 0 && (len(content) < 600 && thinking != "") {
			fmt.Fprintln(os.Stderr, "\n> ⚡ [System Nudge]: SLEEP after planning. Forcing execution in 5 secs...")
			time.Sleep(5 * time.Second)
			remindAiFunc("Continue. If completed replied with string 'Task completed'")
			continue
		}
		// Wrong tool call format, which not captured by xml tool call etc. qwen flash sometimes
		// Assembled from character codes so this source never contains the literal
		// tool-call markup (the old inline pattern hand-escaped angle brackets).
		const (
			lt = "\u003C" // less-than
			gt = "\u003E" // greater-than
		)
		ptn := regexp.MustCompile(`(?ms)^.*(` + lt + `?tool_call` + gt + `|` + lt + `?invoke [^` + gt + `]*` + gt + `).*(` + lt + `/tool_call` + gt + `|` + lt + `/invoke` + gt + `)`)
		if ptn.MatchString(content) {
			fmt.Fprintln(os.Stderr, "\n> ⚡ [System Nudge]: Wrong tool_call. Forcing execution in 5 secs...")
			time.Sleep(5 * time.Second)
			remindAiFunc("You generated wrong tool_call format or func name, param. Carefull. Continue")
			continue
		}
		// No tool calls — we're done
		if len(toolCalls) == 0 {
			// Pending offload instruction, but the model answered with TEXT
			// instead of calling save_context_summary. Exiting here would
			// leave the instruction in the history: the next iteration would
			// append ANOTHER one and resend the still over-budget context —
			// the repeated-nudge loop. Force the window rebuild NOW: the
			// model's text is its summary; rebuildOffloadWindow falls back
			// to the deterministic structured summary if it's unusable.
			if pendingOffloadInstruction && offloadArmed(config) {
				pendingOffloadInstruction = false
				// The model's text IS the summary when it skipped the tool.
				// Thin replies ("ok", a single line) fall through to the
				// deterministic structured fallback inside
				// rebuildOffloadWindow instead of becoming the whole summary.
				summary := ""
				if len(strings.TrimSpace(content)) >= 40 {
					summary = content
				}
				if summary == "" {
					summary = capturedOffloadSummary
					capturedOffloadSummary = ""
					capturedOffloadPath = ""
				}
				fmt.Fprintf(os.Stderr, "📊 Offload mode: model answered the instruction without the tool — rebuilding window in-place (~%d tokens)... ", estimateTokens(workingMsgs))
				workingMsgs = rebuildOffloadWindow(ctx, config, workingMsgs, summary)
				noteOffloadRebuild(true)
				fmt.Fprintln(os.Stderr, "done")
				continue
			}
			pendingOffloadInstruction = false
			finalizeTurn()
			// Trim trailing newlines from the response to avoid blank lines
			content := strings.TrimRight(accumulatedContent.String(), "\n\r")
			thinking := strings.TrimRight(accumulatedThinking.String(), "\n\r")
			return askAIReturn(content, thinking, workingMsgs, nil)
		} else {
			foundAndExecToolCall = false // reset it here
			pendingOffloadInstruction = false
		}
		// Append the assistant's tool-call turn
		workingMsgs = append(workingMsgs, Message{
			Role:      "assistant",
			Content:   content,
			ToolCalls: toolCalls,
		})

		// Execute each tool call via MCP
	toolLoop:
		for _, tc := range toolCalls {
			// The internal offload tool never goes through the MCP permission
			// gate: it is built-in, runs entirely in-process, and writes only
			// into the config dir. A model-set MCPPermissions entry (or a name
			// matching an "ask"-class pattern) must not be able to block it —
			// a denied save_context_summary would silently break the whole
			// offload flow.
			if tc.Function.Name == offloadToolName {
				var args struct {
					Path    string `json:"path"` // model-proposed artifact name (sanitized)
					Summary string `json:"summary"`
				}
				_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
				if strings.TrimSpace(args.Summary) != "" {
					capturedOffloadSummary = args.Summary
				}
				if p := strings.TrimSpace(args.Path); p != "" {
					capturedOffloadPath = p
				}
				// ONE-SHOT RULE: this window has already been offloaded — the
				// summary is in place. A second save_context_summary call is the
				// mimic loop (the model sees the rebuilt summary in-context and
				// re-emits it as a tool call — capture → fold → capture → fold,
				// forever: the "Offload capture (disarmed) … window already
				// offloaded — folding …" ping-pong). Answer with a tool result
				// that points at the existing summary and tells the model to
				// continue the task — never rebuild again, and never append a
				// new summarize instruction. The result stays in the window
				// (only the assistant turn carrying it is stripped later), so
				// the pairing stays valid and the next model call sees the
				// answer and continues.
				if offloadAlreadyOffloaded() {
					fmt.Fprintln(os.Stderr, "📊 Offload mode: save_context_summary called again — answering with 'already offloaded' (no second rebuild)")
					// The mimic call's argument must NOT stay captured: we are not
					// rebuilding from it, and a later pickOffloadSummary in this
					// turn (overflow path, text-answer path) would resurrect this
					// echoed summary as if it were a fresh one.
					capturedOffloadSummary = ""
					capturedOffloadPath = ""
					workingMsgs = append(workingMsgs, Message{
						Role:       "tool",
						ToolCallID: tc.ID,
						Name:       tc.Function.Name,
						Content:    "ok: the context was already offloaded — the summary is in place. Do NOT call save_context_summary again; continue the task.",
					})
					continue
				}
				// In-place offload: the model answered the injected summarize
				// instruction with the tool right here in the live turn (or
				// called the tool on its own initiative — offload disarmed;
				// both paths take the SAME rebuild below, so a spontaneous
				// model-triggered offload behaves exactly like the CLI
				// /offload trigger). Rebuild the window NOW (system head +
				// summary + last pairs, capped at half the budget), then break
				// straight back to the top of the loop — do NOT append the
				// tool result or call the model again for a "final response".
				// The rebuild wipes the tool turn anyway, so an extra model
				// call there would just be a wasted round-trip. The rebuilt
				// context is prefilled once and the model continues with its
				// real task.
				if capturedOffloadSummary == "" {
					capturedOffloadSummary = args.Summary
				}
				if strings.TrimSpace(capturedOffloadSummary) == "" {
					// Degenerate empty tool call (truncated args). Tell the
					// model the capture failed so the loop continues with a
					// valid tool result instead of rebuilding on nothing.
					workingMsgs = append(workingMsgs, Message{
						Role:       "tool",
						ToolCallID: tc.ID,
						Name:       tc.Function.Name,
						Content:    "error: empty summary — call " + offloadToolName + " again with the full summary text",
					})
					continue
				}
				fmt.Fprintf(os.Stderr, "📊 Offload mode%s: rebuilding context in-place (~%d tokens)... ",
					map[bool]string{true: " (model-initiated)", false: ""}[offloadArmed(config)], estimateTokens(workingMsgs))
				workingMsgs = rebuildOffloadWindow(ctx, config, workingMsgs, capturedOffloadSummary)
				fmt.Fprintln(os.Stderr, "done")
				// The capture is consumed by the rebuild; clear it so a
				// later pickOffloadSummary in this turn cannot resurrect a
				// stale summary.
				capturedOffloadSummary = ""
				capturedOffloadPath = ""
				noteOffloadRebuild(offloadArmed(config))
				foundAndExecToolCall = true
				sessionStats.RecordToolCall(true)
				// Skip the tool-result append below (the rebuild wiped the
				// tool turn anyway) and go straight back to the top of the
				// loop.
				break toolLoop
			}

			// --- 1. PREPARE ARGUMENT DISPLAY (Pretty Print) ---
			var argsDisplay string
			var argsMap map[string]interface{}

			// Attempt to parse and pretty-print the JSON arguments
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &argsMap); err != nil {
				// If AI sent invalid JSON, just show the raw string so the user can still see it
				argsDisplay = tc.Function.Arguments
			} else {
				pretty, _ := json.MarshalIndent(argsMap, "    ", "  ")
				argsDisplay = string(pretty)
			}

			// --- 2. PERMISSION CHECK ---
			perm := getEffectivePermission(tc.Function.Name, &config)
			allowed := true

			switch perm {
			case "deny":
				fmt.Fprintf(os.Stderr, "\n🚫 Permission Denied: Tool '%s' is blocked.\n", tc.Function.Name)
				allowed = false
			case "ask":
				fmt.Fprintf(os.Stderr, "\n⚠️  Tool '%s' requires permission.\n", tc.Function.Name)
				fmt.Fprintf(os.Stderr, "   Arguments:\n%s\n", argsDisplay) // Print arguments BEFORE asking
				fmt.Fprintf(os.Stderr, "   Allow? [y/N/auto]: ")

				var response string
				// Use Scanln to wait for user input
				fmt.Scanln(&response)
				// y / yes / auto all allow. "auto" additionally grants the tool
				// permission for all future calls. Anything else is a deny.
				allowed = false
				response = strings.ToLower(strings.TrimSpace(response))
				switch response {
				case "y", "yes", "auto":
					allowed = true
				}
				if !allowed {
					fmt.Fprintf(os.Stderr, "❌ User denied permission for '%s'.\n", tc.Function.Name)
				}
				if response == "auto" {
					fmt.Fprintf(os.Stderr, "✅ User granted permission for all future calls to '%s'.\n", tc.Function.Name)
					// Update the config to allow this tool in future calls
					config.MCPPermissions[tc.Function.Name] = "auto"
					if !nonInteractive {
						saveConfig()
					}
				}
			}

			// --- 3. EXECUTION ---
			var toolResult string
			if !allowed {
				toolResult = fmt.Sprintf("error: permission denied for tool %s (policy: %s)", tc.Function.Name, perm)
			} else {
				fmt.Fprintf(os.Stderr, "\n🔧 Calling tool: %s\n", tc.Function.Name)

				// We already parsed argsMap above, let's reuse it or re-parse for the actual call
				var finalArgs map[string]interface{}
				if err := json.Unmarshal([]byte(tc.Function.Arguments), &finalArgs); err != nil {
					finalArgs = map[string]interface{}{}
				}

				// (The internal save_context_summary tool is intercepted at
				// the top of the tool loop, before the permission gate — it
				// never reaches this point.)
				if activeMCP != nil {
					toolResult, err = activeMCP.CallTool(tc.Function.Name, finalArgs)
					if err != nil {
						toolResult = fmt.Sprintf("error: %v", err)
						fmt.Fprintf(os.Stderr, "   ❌ Tool error: %v\n", err)
						fmt.Fprintf(os.Stderr, "   💡 Tip: run /mcp schema to check expected argument names\n")
					} else {
						if config.Debug {
							fmt.Fprintf(os.Stderr, "   ✅ result: %s\n", toolResult)
						}
						foundAndExecToolCall = true
					}
				} else {
					toolResult = "error: no MCP client connected"
				}
				fmt.Fprintln(os.Stderr, "\n✅ Calling tool: done")
			}
			// Record the outcome for /stat — every failure path above sets the
			// "error: ..." prefix on toolResult.
			sessionStats.RecordToolCall(!strings.HasPrefix(toolResult, "error:"))

			// Always append the tool result (including permission-denied errors) so the
			// model receives a result for every tool call it made.
			workingMsgs = append(workingMsgs, Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Name:       tc.Function.Name,
				Content:    toolResult,
			})
		}
		// Tool results appended — loop back to call the model for its final response.
	}
}

// streamOnce does one SSE request, printing text, prepare tools for one turn and returns
// (content, thinking, toolCalls, error). Tool call if detected and parsed ok will end the turn.
// quiet suppresses console output and MCP tool injection — used by the
// context-compression sub-call so a summary cannot hijack the tool loop or
// spam the user's terminal mid-conversation.
func streamOnce(ctx context.Context, config Config, msgs []Message, quiet bool, extraTools ...map[string]interface{}) (string, string, []ToolCall, error) {
	globalStats.StreamStarted()
	defer globalStats.StreamFinished()

	// The API rejects an empty messages list with
	// "messages must be a non-empty list: send at least one message".
	// Never build the request with zero messages — treat it as a context
	// overflow so askAI trims and retries instead of burning the retry
	// budget on an unfixable 400.
	if len(msgs) == 0 {
		return "", "", nil, fmt.Errorf("%w: history is empty — nothing to send", errContextExceeded)
	}

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream() // Clean up resources when function exits

	reqBody := map[string]interface{}{
		"model":      config.Model,
		"max_tokens": config.MaxTokens,
		"messages":   msgs,
		"stream":     true,
	}

	if config.Temperature > 0 {
		reqBody["temperature"] = config.Temperature
	}
	if config.TopP > 0 {
		reqBody["top_p"] = config.TopP
	}
	if config.TopK > 0 {
		reqBody["top_k"] = config.TopK
	}
	if config.MinP > 0 {
		reqBody["min_p"] = config.MinP
	}
	// Thinking level. Top-level "reasoning_effort" on /v1/chat/completions —
	// llama-server (and OpenAI) read it; omitting it leaves the server default.
	if config.ReasoningEffort != "" {
		reqBody["reasoning_effort"] = config.ReasoningEffort
	}

	// Inject MCP tools if connected.
	// QUIET calls (e.g. the context-compression sub-call) must not get
	// MCP tools: a summarisation answer that turns into a tool call has
	// nowhere to go and would silently fail the summary. Explicitly passed
	// extraTools (e.g. the internal save_context_summary tool for an offload
	// turn) are always advertised, even on a quiet call — that is exactly the
	// one tool the offload sub-call needs.
	var toolList []map[string]interface{}
	if !quiet && activeMCP != nil && len(activeMCP.Tools()) > 0 {
		visibleTools := parseAndFilterToolsRegex(activeMCP.Tools(), config.BlockedTools)
		toolList = append(toolList, ToOpenAITools(visibleTools)...)
	}
	toolList = append(toolList, extraTools...)
	if len(toolList) > 0 {
		reqBody["tools"] = toolList
		reqBody["tool_choice"] = "auto"
	}
	// When the ONLY advertised tools are the internal offload tools (a
	// summary sub-call — quiet plus extraTools, no MCP tools), force the
	// backend to use the tool channel: llama-server then injects the tool
	// grammar at generation time, so the model answers with a well-formed
	// save_context_summary call instead of free-form text. With MCP tools in
	// the mix "auto" stays, so live turns are unaffected.
	if quiet && len(toolList) == len(extraTools) && len(extraTools) > 0 {
		reqBody["tool_choice"] = "required"
	}

	jsonValue, _ := json.Marshal(reqBody)
	client := &http.Client{Timeout: config.Timeout}

	req, err := http.NewRequestWithContext(streamCtx, "POST", config.BaseURL, bytes.NewBuffer(jsonValue))
	if err != nil {
		return "", "", nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if config.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+config.APIKey)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", "", nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		content, thinking, toolCalls, err := HandleAPIErrorFromLlamaServer(resp.StatusCode, string(body))
		// Mark context overflow distinctly so askAI can trim and retry.
		errMsg := err.Error()
		if err != nil && (strings.Contains(errMsg, "exceed_context_size") ||
			strings.Contains(errMsg, "exceeds the available context size") ||
			strings.Contains(errMsg, "request exceeds the context window") ||
			// OpenAI-style body used by other gateways ("prompt is too long:
			// 96955 > 64000") — must be tagged too, or offloadContext's
			// both-attempts-failed check never sees errContextExceeded and
			// the overflow escapes to the generic retry loop.
			strings.Contains(errMsg, "prompt is too long") ||
			strings.Contains(errMsg, "context_length_exceeded")) {
			return content, thinking, toolCalls, fmt.Errorf("%w: %s", errContextExceeded, err.Error())
		}
		// Tag the "server cannot parse tool-call arguments (JSON) in what we
		// sent it" class so askAI can sanitize our own history and nudge —
		// instead of treating it as a terminal error. Matched on the body,
		// which carries the full llama-server message including the
		// json.exception.parse_error detail.
		if err != nil && isEndpointParseError(err) {
			return content, thinking, toolCalls, fmt.Errorf("%w: %s", errEndpointParse, err.Error())
		}
		// "Failed to parse messages: Unsupported tool call type: {...}" — a
		// stored tool call in our history has an empty type/id. askAI repairs
		// the shape and resends instead of dying in the generic default arm.
		if err != nil && isUnsupportedToolCallError(err) {
			return content, thinking, toolCalls, fmt.Errorf("%w: %s", errUnsupportedToolCall, err.Error())
		}
		return content, thinking, toolCalls, err
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 4194304), 4194304) // 4Mb large enough for one turn

	var fullContent strings.Builder
	var thinkingContent strings.Builder
	var rawTextBuffer strings.Builder
	var thinkingStarted = false
	var headerPrinted = false
	var serverSignaledStop = false
	var serverOutputTruncated = false // server hit its output/context cap (finish_reason "length")

	// Per-turn tracking for /stat — the elapsed time between arriving chunks
	// is attributed to thinking or answer generation depending on which kind
	// of chunk arrived next.
	var turnThinkingMs int64
	var turnAnswerMs int64
	var turnTokens int64
	var turnLastChunkAt time.Time
	var turnHasChunk bool
	recordChunk := func(kind string, n int) {
		now := time.Now()
		if turnHasChunk {
			elapsed := int64(now.Sub(turnLastChunkAt) / time.Millisecond)
			if kind == "thinking" {
				turnThinkingMs += elapsed
			} else {
				turnAnswerMs += elapsed
			}
		}
		turnTokens += int64(n)
		turnLastChunkAt = now
		turnHasChunk = true
	}
	defer func() {
		if turnHasChunk {
			sessionStats.RecordTurn(turnTokens, turnThinkingMs, turnAnswerMs)
		}
	}()

	// Accumulate tool calls across streaming chunks (indexed by tool call index)
	toolCallAccum := map[int]*ToolCall{}

	// --- Mid-stream stall watchdog ---
	// Some backends (notably MoE / "expert-routed" models when the router
	// misfires) stop emitting SSE bytes entirely mid-generation: no error,
	// no [DONE], no TCP reset — scanner.Scan() just blocks forever.
	// config.Timeout bounds the *whole* request and doesn't help here (a
	// long legitimate generation shouldn't be killed just for being long).
	// What we need is an *inactivity* timeout: if no bytes arrive for
	// stallTimeout, treat the connection as hung, close it to unblock the
	// scanner, and let askAI() send a resume nudge on a fresh request.
	stallTimeout := config.StallTimeout
	if stallTimeout <= 0 {
		stallTimeout = 45 * time.Second
	}
	var lastActivity atomic.Int64
	lastActivity.Store(time.Now().UnixNano())
	var stalled atomic.Bool
	stopWatchdog := make(chan struct{})
	defer close(stopWatchdog)

	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopWatchdog:
				return
			case <-streamCtx.Done():
				return
			case <-ticker.C:
				last := time.Unix(0, lastActivity.Load())
				if time.Since(last) >= stallTimeout {
					stalled.Store(true)
					fmt.Fprintf(os.Stderr, "\n> ⚠️  [Watchdog] No stream activity for %s — cancelling request and forcing recovery...\n", stallTimeout)
					cancelStream()
					return
				}
			}
		}
	}()

	debugHistory := make([]string, 10)
	historyIdx := 0
	var expectedSessionID string

	for scanner.Scan() {
		// Any successful read — even a keepalive/ping line — counts as activity.
		lastActivity.Store(time.Now().UnixNano())

		if streamCtx.Err() != nil {
			break
		}
		if serverSignaledStop {
			continue
		}

		line := strings.TrimSpace(scanner.Text())
		// Guard the file itself: DEBUG_LEVEL=2 can be set in a hand-edited
		// .aigdotenv without DEBUG=on, leaving debugFile nil (main only
		// opens it when config.Debug is true) — a nil deref panic here.
		if config.DebugLevel == "2" && debugFile != nil {
			debugFile.WriteString(line + "\n")
			debugFile.Sync()
		}
		debugHistory[historyIdx%10] = line
		historyIdx++
		if line == "" || line == "data: [DONE]" || !strings.HasPrefix(line, "data: ") {
			continue
		}

		streamData := strings.TrimPrefix(line, "data: ")
		var streamResp Response
		if err := json.Unmarshal([]byte(streamData), &streamResp); err != nil {
			continue
		}

		// Protect against interleaved multi-session packet bleeding
		if expectedSessionID == "" && streamResp.ID != "" {
			expectedSessionID = streamResp.ID
		}
		if expectedSessionID != "" && streamResp.ID != expectedSessionID {
			continue
		}
		if len(streamResp.Choices) == 0 {
			continue
		}

		choice := streamResp.Choices[0]
		delta := choice.Delta

		// Handle explicit server finish signals safely
		if choice.FinishReason != "" {
			switch choice.FinishReason {
			case "tool_calls":
				serverSignaledStop = true
			case "stop":
				// If we have any tools gathered (JSON or text-fallback), halt cleanly
				if len(toolCallAccum) > 0 {
					serverSignaledStop = true
				}
			case "length":
				// Backend hit its max output / remaining context cap — the
				// response was cut off mid-generation. Flag it so the caller
				// can trim the context and retry instead of accepting a
				// truncated answer as final.
				serverOutputTruncated = true
			}
		}

		// 1. Unpack Thinking content (Handles raw XML parallel tool leakages)
		if delta.ReasoningContent != "" {
			rc := delta.ReasoningContent
			thinkingContent.WriteString(rc)
			rawTextBuffer.WriteString(rc)

			if !quiet { // loop detection only for real conversation turns, not summary sub-calls
				for _, s := range sentencesWhenAILoop {
					if strings.Contains(fullContent.String(), s) {
						countSentencesWhenAILoop++
						if !config.AutoNudgeDisabled && countSentencesWhenAILoop > 10 {
							countSentencesWhenAILoop = 0
							return fullContent.String(), thinkingContent.String(), []ToolCall{}, fmt.Errorf("AI HAS STUCK LOOP")
						}
					}
				}
				if len(fullContent.String()) > 600 { // Only collect if this is is large enough to form a paragraph
					if aiRestResponsePtn.MatchString(fullContent.String()) {
						repeatedPatternCount++
					}
					if randomSentence == "" { // looks like first sentence in a para. is most repeated
						randomSentences, _ := getSentencesAtPosition(fullContent.String(), "0")
						if len(randomSentences) > 0 {
							randomSentence = randomSentences[0]
						}
					} else {
						if strings.Contains(fullContent.String(), randomSentence) {
							randomSentenceCount++
						}
					}
					if repeatedPatternCount > config.MaxRepeatPattern {
						if !config.AutoNudgeDisabled {
							return fullContent.String(), thinkingContent.String(), []ToolCall{}, fmt.Errorf("AI HAS STUCK LOOP")
						}
					}
					if randomSentenceCount > config.MaxRepeatPattern {
						if !config.AutoNudgeDisabled {
							return fullContent.String(), thinkingContent.String(), []ToolCall{}, fmt.Errorf("AI HAS STUCK LOOP")
						}
					}
				}
			}
			// Check if a raw text XML tool block has completed its declaration
			if strings.Contains(rawTextBuffer.String(), "</tool_call>") {
				parsedCalls := parseRawXmlTools(rawTextBuffer.String())
				for _, tc := range parsedCalls {
					// Map parallel text tools using a non-colliding key index offset
					key := 100 + tc.Index
					if _, exists := toolCallAccum[key]; !exists {
						localCopy := tc // Create local scope copy for map pointer preservation
						toolCallAccum[key] = &localCopy
						fmt.Fprintf(os.Stderr, "\n> 🔧 Planning tool call (Text-Fallback): %s\n", localCopy.Function.Name)
					}
				}
				// Find the position of the last closing tag we just processed
				lastCloseIdx := strings.LastIndex(rawTextBuffer.String(), "</tool_call>")
				if lastCloseIdx != -1 {
					// Keep everything that came AFTER the closing tag (like the next opening tag)
					remainingText := rawTextBuffer.String()[lastCloseIdx+len("</tool_call>"):]
					rawTextBuffer.Reset()
					rawTextBuffer.WriteString(remainingText)
				}
			}

			tokenCount := len(strings.Fields(rc))
			globalStats.TokenArrived(tokenCount)
			recordChunk("thinking", tokenCount)

			if !quiet && aiThoughtBecomeMentalPtn.MatchString(rc) {
				if !config.AutoNudgeDisabled {
					return fullContent.String(), thinkingContent.String(), []ToolCall{}, fmt.Errorf("AI HAS BECOME MENTAL")
				}
			}
			if !quiet {
				if config.ShowThinking {
					if !thinkingStarted {
						log.Print("\n> 🤔 Thinking...\n")
						thinkingStarted = true
					}
					fmt.Fprint(os.Stderr, rc)
					os.Stderr.Sync()
				} else if !thinkingStarted {
					log.Print("\n> 🤔 Thinking hidden, run /showthink on to enable\n")
					thinkingStarted = true
				}
			}
			continue
		}

		// Handle late finish triggers safely if the server flags stop state
		if choice.FinishReason != "" && (choice.FinishReason == "tool_calls" || choice.FinishReason == "stop") {
			if len(toolCallAccum) > 0 {
				serverSignaledStop = true
				continue
			}
		}

		// 2. Unpack Regular text content
		if delta.Content != "" {
			tokenCount := len(strings.Fields(delta.Content))
			globalStats.TokenArrived(tokenCount)
			recordChunk("answer", tokenCount)

			if !quiet {
				if !headerPrinted {
					log.Print("\n> 📝 Response:\n")
					headerPrinted = true
				}
				fmt.Fprint(os.Stdout, delta.Content)
				os.Stdout.Sync()
			}
			fullContent.WriteString(delta.Content)

			if !quiet {
				if aiRestResponsePtn.MatchString(delta.Content) {
					repeatedPatternCount++
				}
				if repeatedPatternCount > config.MaxRepeatPattern {
					break
				}
			}
			continue
		}

		// 3. Unpack standard JSON Tool call deltas safely
		for _, tcDelta := range delta.ToolCalls {
			key := tcDelta.Index
			// Some backends (notably llama-server with certain chat templates)
			// stream EVERY tool call with index 0. Accumulating purely by index
			// then glues parallel calls together: names concatenate
			// ("readwrite"), arguments interleave into invalid JSON, and the
			// second call's id overwrites the first's. Detect the boundary by
			// a non-empty id (or a name arriving on an already-named slot) and
			// start a fresh accumulator for it instead.
			if existing, ok := toolCallAccum[key]; ok &&
				(tcDelta.ID != "" || (tcDelta.Function.Name != "" && existing.Function.Name != "")) {
				// Same id (or a name continuation of an already-named slot
				// with no id on this delta) keeps accumulating; anything else
				// is a NEW call the backend squeezed onto the same index.
				sameCall := tcDelta.ID == existing.ID ||
					(tcDelta.ID == "" && tcDelta.Function.Name != "" && existing.Function.Name != "")
				if !sameCall {
					key = key + nextFreeToolCallKey(toolCallAccum)
				}
			}
			if _, exists := toolCallAccum[key]; !exists {
				toolCallAccum[key] = &ToolCall{Index: key}
			}
			tc := toolCallAccum[key]

			// Announce the JSON call as soon as the function name arrives
			if tcDelta.Function.Name != "" && tc.Function.Name == "" {
				log.Printf("\n> 🔧 Planning tool call (JSON): %s\n", tcDelta.Function.Name)
			}

			if tcDelta.ID != "" {
				tc.ID = tcDelta.ID
			}
			if tcDelta.Type != "" {
				tc.Type = tcDelta.Type
			}
			if tcDelta.Function.Name != "" {
				tc.Function.Name += tcDelta.Function.Name
			}
			tc.Function.Arguments += tcDelta.Function.Arguments
			// Capture Gemini thought_signature — treat as opaque blob, don't concatenate
			if tcDelta.ExtraContent != nil && tcDelta.ExtraContent.Google != nil {
				sig := tcDelta.ExtraContent.Google.ThoughtSignature
				if sig != "" {
					if tc.ExtraContent == nil {
						tc.ExtraContent = &ExtraContent{Google: &GoogleExtraContent{}}
					}
					tc.ExtraContent.Google.ThoughtSignature = sig // overwrite, not append
				}
			}
		}
	} // scanner end

	// 1. Explicitly check your atomic watchdog flag first
	if stalled.Load() {
		return fullContent.String(), thinkingContent.String(), nil, fmt.Errorf("AI STREAM STALLED")
	}

	// 2. Check if the parent context was canceled by the user/system
	if ctx.Err() != nil {
		return fullContent.String(), thinkingContent.String(), nil, ctx.Err()
	}

	// 3. Catch generic network errors (unrelated to your watchdog)
	if err := scanner.Err(); err != nil {
		log.Printf("[ERR] scanner error %s\n", err.Error())
		return fullContent.String(), thinkingContent.String(), nil, fmt.Errorf("stream error: %v", err)
	}

	// Collect accumulated tool calls safely using a range loop over the map
	var toolCalls []ToolCall
	var errDetectMalformToolCall error = nil
	var malformedReasons []string
	for _, tc := range toolCallAccum {
		if tc == nil || tc.Type != "function" || strings.TrimSpace(tc.Function.Name) == "" {
			log.Printf("⚠️ Invalid - Type %s - Funcname %s\n ", tc.Type, tc.Function.Name)
			errDetectMalformToolCall = fmt.Errorf("MALFORMED TOOL CALL")
			malformedReasons = append(malformedReasons, fmt.Sprintf("call with empty function name or type %q", tc.Type))
			continue
		}

		args := strings.TrimSpace(tc.Function.Arguments)
		if args == "" {
			fmt.Fprintf(os.Stderr, "\n> ⚠️ Ignoring incomplete tool call (missing args): %s\n", tc.Function.Name)
			errDetectMalformToolCall = fmt.Errorf("MALFORMED TOOL CALL")
			malformedReasons = append(malformedReasons, fmt.Sprintf("%s: missing arguments", tc.Function.Name))
			continue
		}

		// Perform validation check on completed strings
		var tmp interface{}
		if err := json.Unmarshal([]byte(args), &tmp); err != nil {
			fmt.Fprintf(os.Stderr, "\n> ⚠️ Ignoring malformed tool call %s: %v\n", tc.Function.Name, err)
			errDetectMalformToolCall = fmt.Errorf("MALFORMED TOOL CALL")
			malformedReasons = append(malformedReasons, fmt.Sprintf("%s: arguments are not valid JSON (%v)", tc.Function.Name, err))
			continue
		}

		if config.Debug {
			log.Printf("CALL TOOL: %+v\n", tc)
		}
		toolCalls = append(toolCalls, *tc)
	}
	// Trigger cutoff dumps only if the turn processed completely empty
	if len(toolCalls) == 0 && fullContent.Len() == 0 && thinkingContent.Len() == 0 {
		fmt.Fprintln(os.Stderr, "\n--- 🚨 STREAM CUTOFF DETECTED (LAST 10 LINES) ---")
		for i := 0; i < 10; i++ {
			line := debugHistory[(historyIdx+i)%10]
			if line != "" {
				if config.Debug && debugFile != nil {
					debugFile.WriteString(line + "\n")
					debugFile.Sync()
				} else {
					fmt.Fprintln(os.Stderr, line)
				}
			}
		}
		// If the backend explicitly said finish_reason "length", this cutoff
		// is a context/output cap, not a mystery: route it to the trim path
		// (errOutputTruncated) instead of the generic cutoff class. Without
		// this, a truncated stream killed the whole turn at askAI's
		// classification step before the nudge case could ever run.
		if serverOutputTruncated {
			// The model spent the whole output budget on hidden reasoning and
			// produced no visible text: errOutputCapHit (the output cap), NOT a
			// full context. askAI answers with a "be concise" nudge and leaves
			// the window alone.
			fmt.Fprintf(os.Stderr, "\n> 📏 [Watchdog] Empty stream ended with finish_reason=length (max_tokens=%d) — output cap, not a full context (~%d tokens in window)\n",
				config.MaxTokens, contextSize(msgs))
			return fullContent.String(), thinkingContent.String(), toolCalls, errOutputCapHit
		}
		// Tag with the sentinel so askAI's errors.Is classification recognizes
		// it; a bare fmt.Errorf fell through to the default arm and ended the
		// turn with "Error: STREAM CUTOFF DETECTED" instead of nudging.
		return fullContent.String(), thinkingContent.String(), toolCalls, fmt.Errorf("%w: stream ended with no content, text, or usable tool call", errStreamCutoff)
	}
	if errDetectMalformToolCall != nil && len(toolCalls) == 0 {
		// Carry the concrete reasons in the error text so the askAI nudge can
		// tell the model exactly what to fix instead of a generic warning.
		return fullContent.String(), thinkingContent.String(), toolCalls,
			errMalformedToolCall(strings.Join(malformedReasons, "; "))
	}
	// The server stopped on its OUTPUT cap (finish_reason=length). That is the
	// model running out of max_tokens — NOT proof that the CONTEXT is full, and
	// with max_tokens == ContextLimit (one knob, on purpose) it usually means
	// nothing more than "the answer wanted more room than the budget allows".
	// Tagged distinctly so askAI nudges for a shorter answer instead of
	// compressing a window that may be far under budget (the offload runaway).
	if serverOutputTruncated && len(toolCalls) == 0 {
		fmt.Fprintln(os.Stderr, fmt.Sprintf("\n> 📏 [Watchdog] Output hit the max_tokens cap (%d) — asking for a shorter answer, context untouched (~%d tokens in window)",
			config.MaxTokens, contextSize(msgs)))
		return fullContent.String(), thinkingContent.String(), toolCalls, errOutputCapHit
	}

	// Summary-sub-call fallback: the backend ignored the forced tool channel
	// and replied with plain text. Salvage the answer into a synthetic
	// save_context_summary tool call so downstream capture (pickOffloadSummary
	// / tryAISummary) sees one uniform primary path — the same tool-call
	// mechanism everywhere, text only as the last resort. Any non-empty text
	// answer from a quiet sub-call that advertises only the internal tools is
	// the summary.
	if quiet && len(toolCalls) == 0 && fullContent.Len() > 0 {
		body := strings.TrimSpace(fullContent.String())
		if i := strings.Index(body, "{"); i > 0 {
			body = strings.TrimSpace(body[:i]) // drop anything after the JSON block
		}
		syn := ToolCall{Index: 0, ID: "offload-text-fallback", Type: "function"}
		syn.Function.Name = offloadToolName
		if argBytes, mErr := json.Marshal(map[string]string{"summary": body}); mErr == nil {
			syn.Function.Arguments = string(argBytes)
		}
		fmt.Fprintln(os.Stderr, "📝 Summary sub-call answered with text — salvaged into a save_context_summary call")
		return fullContent.String(), thinkingContent.String(), []ToolCall{syn}, nil
	}

	return fullContent.String(), thinkingContent.String(), toolCalls, nil
}

// nextFreeToolCallKey returns an offset that makes tcDelta's accumulator key
// unique. Base keys are the backend's tool-call index (usually 0,1,2…) and
// the text-fallback parser uses 100+i, so the search starts above that range
// and grows until no accumulator holds the key.
func nextFreeToolCallKey(accum map[int]*ToolCall) int {
	key := 1000
	for {
		if _, taken := accum[key]; !taken {
			return key
		}
		key++
	}
}

// This func will handle and automate some actions when llama-server return messages
func HandleAPIErrorFromLlamaServer(statusCode int, body string) (string, string, []ToolCall, error) {
	/* {"error":{"code":400,"message":"request (132126 tokens) exceeds the available context size (132096 tokens), try increasing it","type":"exceed_context_size_error", n_prompt_tokens":132126,"n_ctx":132096}}
	 */
	return "", "", nil, fmt.Errorf("API Error: %s", body)
}
