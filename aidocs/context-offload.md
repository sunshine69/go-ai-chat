# Context Offload

A mode of `aig` that keeps long sessions within the model's context window by
**summarizing the conversation to a file and restarting the window**, instead
of compressing the middle of the context in-band.

Toggled with `/offload on` (persisted as `OFFLOAD_CONTEXT=on` in
`.aigdotenv`). Off by default.

## Why

The default compression keeps everything in one window: it summarizes the
middle of the conversation and splices the summary back between the preserved
head and tail. That works, but for very long sessions the summary itself
competes with the live conversation for the same window, and there is no
durable place to put long artifacts.

Offload mode takes a different approach used by several coding CLIs: once the
context hits the budget, ask the model to summarize *everything so far*, write
it to a markdown file, then reset the working window to a tiny state — the
system prompt, the summary, and the last few turns — so the model can keep
working from a clean, small context.

## Trigger

The **same** budget knob as everything else: `CONTEXT_LIMIT` (set with
`/ctx set`). There is no separate offload threshold. Call the value **N**:
when the estimated token count of the working history reaches N, offload mode
runs instead of the default in-band compression. Mid tool-call loop the context
may burst up to **2×N** so the model can carry complete tool results within one
turn.

There is ONE size rule on both sides of that trigger: **compression always
lands at or below N/2**. `MAX_CONTEXT_TOKENS` (the endpoint's physical window)
is not a size knob — it only clamps the target down when N/2 would not fit.

Token counts are estimated locally (~4 chars/token + per-message overhead +
tool-call argument size), not reported by the backend.

## Flow

When the budget is reached and `/offload on`:

1. **Inject a control message.** A transient user message instructs the model
   to summarize the whole conversation and call the internal tool. It is not
   persisted into the rebuilt context.

   > Call the `save_context_summary` tool exactly once with:
   > - `"summary"`: a dense, complete summary of this whole conversation —
   >   decisions, key facts and figures (verbatim), file paths and code, tool
   >   calls and outcomes, open questions. Omit pleasantries.
   > - `"path"`: a simple filename like `context-YYYY-MM-DD.md`.

2. **The model calls the internal tool.** `save_context_summary(path, summary)`
   is a built-in tool handled entirely in-process — **no MCP server is
   required**. It is advertised on every live turn (so the model can always
   call it), and on the offload sub-call. The sub-call runs on the summary
   model (`SUMMARY_MODEL` → main model) against the summary endpoint
   (`SUMMARY_MODEL_URL` → main endpoint) with `SUMMARY_MODEL_TIMEOUT`; it
   re-sends the whole live history (system head + instruction + conversation)
   so the backend prefix-caches everything up to the instruction — no extra
   prefill for the conversation itself. On live turns the instruction is
   appended to the live history and answered by the very same turn, so no
   extra round-trip at all.

3. **`aig` captures the summary in memory.** The summary is read straight from
   the tool call's arguments (no file read-back). `aig` also accepts a summary
   the model put inline in its text, and keeps the most substantial of the
   candidates — so a truncated tool call doesn't lose a good inline summary.

4. **Write the artifact.** The summary is written to `<configdir>/<name>.md`
   (`~/.aig/`) as a durable copy. This is best-effort; if the write fails the
   summary is still kept in the live context (the in-context note then says
   so explicitly). The rebuilt window's summary message carries the marker
   `[Conversation summary — context offloaded]` and a note that a copy is
   saved on disk (or, when the write failed, that no copy exists).

5. **Rebuild the window.** The working context is reset to:
   - the **system head** (system prompt), verbatim;
   - **one user message** carrying the summary inline, prefixed with the
     marker `[Conversation summary — context offloaded]` and a note that a copy
     is saved on disk. The note is written as **status, never as a command**
     ("Context offload is COMPLETE — this is that summary; no further
     summarizing or `save_context_summary` call is needed"). Because
     `save_context_summary` is advertised on *every* model call, a rebuilt
     window that also carried an imperative ("Continue where you left off",
     "summarize the conversation") reads to the model as a fresh summarize
     request: it summarizes again and the tool answers "already offloaded".
     The tool description carries the same stop rule for the same reason.
   - the **last 5 user/assistant pairs**, verbatim (a "pair" is one user
     message plus everything up to the next user message, so an assistant reply
     with its tool calls and results stays together).
   - The size of the next working context MUST be **at most half the `/ctx`
     threshold N** (`CONTEXT_LIMIT / 2`, where N is the value set with
     `/ctx set N` and is also the trigger for compression). If it is larger,
     middle messages are trimmed down to reach that goal — including inside the
     last 5 pairs if it has to be. The worst case is one summary text plus the
     "continue where you left off" request.
   - `MAX_CONTEXT_TOKENS` is only the endpoint's physical window. It never
     raises the target; it can clamp the target **down** (to
     `MAX_CONTEXT_TOKENS / 2`) when N/2 would not fit inside the endpoint. When
     no N is configured at all, `MAX_CONTEXT_TOKENS / 2` is used as a fallback.
     Keeping the target strictly below the trigger is what terminates the loop:
     a target above the trigger lets a window sit between the two numbers,
     nothing ever gets cut, and the already-offloaded path spins.

6. **Continue.** The model answers the latest question from this fresh, small
   context. The normal history persist writes the rebuilt window to
   `.aig/*.json` as usual.

On live turns the offload costs **zero** extra round-trips: the summarize
instruction is appended to the live history, the model answers it with the
tool call in that same turn, the window is rebuilt in place, and the loop
continues — the rebuilt context is prefilled exactly once and carries the
user's real (last) question verbatim. Only the standalone
`offloadContext` path (backend-overflow fallback, tests, batch) spends one
dedicated sub-call.

## Filename safety

The model proposes the `.md` filename. `aig` sanitizes it so it can never write
outside the config directory:

- any directory components are stripped (only the base name is kept);
- `..` is collapsed;
- a `.md` extension is forced;
- an empty/unusable name falls back to `context-<timestamp>.md`.

## Fallback

If the model produces no usable summary — an empty stream, a truncated tool
call, or a result under ~40 characters — `aig` falls back to the deterministic
structured summary (roles, tool calls with arguments, content snippets). A turn
is never lost and the window is never left empty.

## Relationship to default compression

| | Default (`/offload off`) | Offload (`/offload on`) |
|---|---|---|
| What is summarized | the middle of the conversation | the whole conversation |
| Where the summary lives | spliced into the same window | inline + a `.md` file on disk |
| Window after compression | system head + summary + preserved tail | system head + summary + last 5 pairs |
| Model round-trips | one sub-call (AI summary) | zero extra on live turns (in-place rebuild); one sub-call on the overflow fallback path |
| MCP required | no | no (internal tool) |
| Trigger | `CONTEXT_LIMIT` | `CONTEXT_LIMIT` (same) |

## Configuration

| Setting | Env key | Default | Purpose |
|---------|---------|---------|---------|
| Enable offload | `OFFLOAD_CONTEXT` | off | `on` enables offload mode |
| Budget / trigger | `CONTEXT_LIMIT` | — | token budget that triggers compression |
| Summary model | `SUMMARY_MODEL` | `OPENAI_MODEL` | model for the summarize sub-call (both offload and default compression) |
| Summary endpoint | `SUMMARY_MODEL_URL` | main endpoint (`OPENAI_URL`) | optional separate endpoint for the summarize sub-call |
| Summary timeout | `SUMMARY_MODEL_TIMEOUT` | 60s | timeout for the sub-call |

## Commands

- `/offload` — show current state.
- `/offload on` — enable offload mode.
- `/offload off` — use the default in-band compression.

## Implementation

- `aig/offload.go` — tool definition, control message, `offloadContext`,
  `rebuildOffloadWindow`, `offloadSubCfg` (summary model/endpoint selection),
  `writeSummaryArtifact`, `sanitizeSummaryFilename`, `lastNUserPairs`,
  `repairTailToolPairing`, `pickOffloadSummary`, `longestOf`.
- `aig/ai-action.go` — `streamOnce` accepts variadic `extraTools` (the internal
  tool is injected for the offload turn); the tool-execution loop intercepts
  `save_context_summary` in-process.
- `aig/ai-context.go` — `trimContext` branches to `offloadContext` when the
  mode is armed.
- `aig/types.go`, `aig/utils.go`, `aig/main.go`, `aig/help.go` — the
  `OffloadContext` config field, env load/save, the `/offload` command, help.
- `aig/offload_test.go` — unit tests (filename sanitization, pair slicing,
  control message) and a live integration test against the configured endpoint.
