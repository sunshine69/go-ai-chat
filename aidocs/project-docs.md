# Project Documentation

## Overview
- This is a simple Go-based CLI chat tool with MCP (Model Context Protocol) support
- Uses llama-server for local model inference on AMD Ryzen 9 PRO 6950H Mini PC
- Supports OpenAI-compatible API endpoints and MCP stdio/TCP servers

## System Requirements
- Ubuntu 24.04+ with Wayland + labwc window manager
- No GUI apps (no VSCode, minimal browser usage)
- Development in vim/tmux sessions
- ~32GB RAM allocated for CPU-based inference

## Models Available
| Model | Context Size | Notes |
|-------|-------------|-------|
| gemma-4-26B-A4B-it-UD-Q5_K_XL | 24K | Good general purpose |
| Qwen3.6-35B-A3B-Uncensored | 24K | Uncensored variant |

Performance: ~12-20 tok/s on native CPU builds of llama.cpp

## Quick Start
```bash
# Build the CLI and MCP server
go build -o ~/.local/bin/aig chat/*.go
go build -o mcp.exe mcp-stdio-go/main.go

# Run interactive mode
aig

# Non-interactive one-shot in a new session with mcp server
aig /mcp ./mcp.exe /n /q your question here
```

## Commands
| Command | Description |
|---------|-------------|
| `/new` or `/n` | Start new context/session |
| `/add <file>` | Add file contents to context |
| `/r <cmd>` | Run shell command, show output |
| `/m <model>` | Switch model |
| `/url <url>` | Change API endpoint |
| `/timeout <dur>` | Set request timeout (e.g., 30s, 5m) |
| `/exit` or `/q` | Exit REPL |
| `/history` or `/h` | Show current session history |
| `/list` or `/l` | List saved contexts for current model |
| `/use <name>` | Switch to existing context |
| `/del <name>` | Delete a context |
| `/mcp <spec>` | Connect MCP server (tcp://host:port or cmd path) |
| `/mcp off` | Disconnect MCP |
| `/mcp tools` | List available MCP tools |
| `/edit` | Open editor for multi-line input |
| `/ctx` | Show/set the context budget (token limit that triggers compression) |
| `/offload on\|off` | Toggle context offload mode (summarize-to-file + restart window) |

## Configuration
Settings are stored in `~/.aigdotenv`:
- `OPENAI_URL` - API endpoint URL
- `OPENAI_MODEL` - Default model name
- `OPENAI_API_KEY` - API key (if needed)
- `TIMEOUT` - Request timeout duration
- `SHOW_THINKING=true/false` - Show reasoning content
- `CONTEXT_LIMIT` - Token budget that triggers context compression (0 = off)
- `OFFLOAD_CONTEXT=on/off` - Enable context offload mode (see below)
- `SUMMARY_MODEL` - Optional separate model for AI summarization (falls back to `OPENAI_MODEL`)
- `SUMMARY_MODEL_TIMEOUT` - Timeout for the summarization sub-call (default 60s)

## Session Management
Sessions are stored in `~/.aig/` as JSON files. Each session is named by timestamp + query summary + model name.

## Context Management

As a conversation grows it eventually exceeds the model's context window.
`aig` manages this with a single budget knob — `CONTEXT_LIMIT` (set with
`/ctx set`, stored as `CONTEXT_LIMIT` in `.aigdotenv`). When the estimated
token count of the working history reaches the budget, `aig` compresses it.
There are two compression strategies; pick one with `/offload`.

Token counts are estimated (~4 chars/token, plus a small per-message overhead
and the size of any tool-call names/arguments), not taken from the backend.

### Default mode — in-band compression (`/offload off`)

The default. The conversation is compressed **in place**, staying in the one
context window:

- The **system head** (system prompt) and the **first few messages** (the
  conversation anchor) are always kept verbatim.
- The **newest 5 user/assistant pairs** are always preserved verbatim — the
  live exchange is never summarized away.
- The **middle** is summarized. With `SUMMARY_MODEL` set, a separate AI
  sub-call produces the summary (a brand-new blank session: a compression
  system prompt + one user message holding a structured transcript — no
  conversation history, no MCP tools, recursion disabled). Without
  `SUMMARY_MODEL`, a fast deterministic structured summary is used instead
  (roles, tool calls with arguments, content snippets).
- The result is spliced back as `system head + [summary] + preserved tail`.

The budget is where compression *starts*; the compressed context lands at
about **half** the budget, leaving headroom before the next trim fires.

Mid-tool-loop the ceiling is 2× the budget, so a single turn may carry
complete tool results before compression kicks in.

### Offload mode — summarize to file + restart window (`/offload on`)

An alternative strategy for long sessions. Instead of compressing the middle
in-band, at the budget `aig`:

1. Injects a transient control message asking the model to summarize the
   **whole** conversation.
2. The model answers with a dedicated **internal tool**,
   `save_context_summary(path, summary)` — advertised only for that turn, no
   MCP server required.
3. `aig` captures the summary **in memory** directly from the tool call,
   writes a durable `.md` artifact to the config directory, and **rebuilds
   the context** as:
   - the system head (verbatim),
   - one user message carrying the summary **inline** (so it works without
     MCP),
   - the last **5** user/assistant pairs, verbatim.
4. The model continues from that fresh, much smaller window. The normal
   history persist writes it to `.aig/*.json` as usual.

Notes:
- The trigger is the **same** `CONTEXT_LIMIT` knob — offload only changes
  *what happens* at the trigger, not when.
- The model *proposes* the `.md` filename; `aig` sanitizes it (strips
  directory components, collapses `..`, forces a `.md` extension, falls back
  to a timestamped name) so it can never write outside the config directory.
- If the model produces no usable summary (empty/truncated stream), `aig`
  falls back to the deterministic structured summary so a turn is never lost.
- An offload turn costs two model round-trips: one to summarize, one to
  continue from the rebuilt context.

### AI summarization config

| Setting | Env key | Purpose |
|---------|---------|---------|
| Separate summary model | `SUMMARY_MODEL` | Model for the summarization sub-call; falls back to `OPENAI_MODEL` when empty |
| Summary endpoint | `SUMMARY_MODEL_URL` | Optional different endpoint for the summary model |
| Summary timeout | `SUMMARY_MODEL_TIMEOUT` | Timeout for the sub-call (default 60s) |

---
*This doc was auto-generated from README.md and project structure.*
