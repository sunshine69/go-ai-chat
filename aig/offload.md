# Context Offload (`/offload on|off`)

When enabled, offload mode REPLACES the in-band trim/compression entirely
(`trimContext` short-circuits into `offloadContext`). The live conversation is
summarized and the window is rebuilt IN PLACE — no extra context file is
created for the conversation, no separate "fresh session" send.

Knobs: `CONTEXT_LIMIT` (trim budget, `/ctx set`), rebuild target =
`max(512, endpoint maxctx / 2)` (`offloadTargetTokens`), keep the last
`offloadKeepTurns` (5) user-anchored pairs, capped at half the target.
`SUMMARY_MODEL` / `SUMMARY_MODEL_URL` optionally route the summarize sub-call
elsewhere (`offloadSubCfg`).

## Live path (preferred — prefix-cache friendly)

At `budget` (ContextLimit) the loop in `askAI` (ai-action.go) does NOT run
trimContext. Instead:

1. Append ONE short user instruction:
   `[CONTEXT OFFLOAD] Context full. Call save_context_summary now, once,
   with a dense summary ... cap ~N tokens. Do nothing else.`
   (`offloadInstruction`, size from `offloadSummaryBudget` = target −
   system − kept tail − completion headroom). The prompt grows by a few
   tokens, so llama.cpp keeps its prefix cache — no extra prefill.
2. `save_context_summary` is advertised on EVERY live turn (`offloadToolDef`
   passed as extraTools to `streamOnce`), so the model never sees the
   instruction naming a tool it doesn't have.
3. When the tool call lands, the window is rebuilt IN PLACE
   (`rebuildOffloadWindow`): system head + summary + last N pairs. The
   unanswered tool turn is stripped (it would ride into the fresh context and
   be repeated). The rebuilt context is then prefilled exactly ONCE and the
   model continues with the user's real last question. No tool result is
   appended; the turn is not re-called for a "final response".

### Loop guards (ai-action.go + offload.go)

- **Pending-instruction dedup**: if an unanswered `[CONTEXT OFFLOAD]`
  instruction already sits in the history (model answered with text, turn
  interrupted, model ignored it), do NOT append a second one — force a rebuild
  now from the best summary available (`lastOffloadAnswerText`).
- **No-tool-call exit**: if the pending instruction was answered with plain
  text, the text IS the summary; rebuild immediately instead of returning the
  turn.
- **Echo / fold guard** (`rebuildOffloadWindow`): a rebuilt window carries the
  summary as `[Conversation summary — context offloaded]`. A later tool call
  that just re-emits that marker text is an echo — keep existing summary +
  live tail. Only a substantial, non-echo summary supersedes (fold, not stack:
  replace the old summary, keep both tails' worth only when clearly richer).
- **Shrink on echo/fold**: when the rebuilt window is still over target
  (`shrinkOffloadWindow`), cut pairs/summary down — otherwise the loop
  re-triggers offload every turn (ping-pong on fat turns).

## Sub-call path (reactive)

Backend-reported overflow in offload mode (or `trimContext` entering
`offloadContext`) sends: system head + instruction + whole conversation,
quiet + `tool_choice: "required"` when the only tools are the internal ones
(forces the tool channel via llama-server grammar, so the answer is a
well-formed call, not prose). Retry once on the main endpoint if the summary
endpoint fails.

If BOTH attempts error with nothing usable (prompt itself too long), skip the
model entirely and use `buildChunkedStructuredSummary` — deterministic,
newest-first, bounded 12k chars. The rebuild then always succeeds.

## Summary capture priority (`pickOffloadSummary`)

1. `save_context_summary` tool argument (primary),
2. the copy captured in the live tool loop (`capturedOffloadSummary`),
3. plain inline text (model summarized without the tool / truncated call).

An unusable/empty summary falls back to `buildStructuredSummary` (transcript
snippets, no model call).

## Artifacts

- The durable summary copy is written to the config dir as an .md artifact
  (`writeSummaryArtifact`); the conversation context JSON is NOT re-created —
  the rebuilt window lives in the same session history.
- The `[CONTEXT OFFLOAD]` instruction messages and stale tool turns are
  stripped from the kept tail (`dropOffloadInstructions`,
  `stripOffloadToolTurn`) so they never ride into the fresh window.

## Original spec (superseded)

The first spec called for: save context to file, create
`<name>-gen[N].json` whose first user message is the summary, copy the last 5
pairs, append "continue what you left off", and send that to the endpoint.
This was replaced by the in-place flow above because spawning a new session
loses the llama.cpp prefix cache (full re-prefill) and complicates
history bookkeeping. The "last 5 pairs + continue" semantics survive as the
rebuilt window: system + summary + last pairs, then the loop continues with
the user's actual last question.