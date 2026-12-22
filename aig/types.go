package main

import (
	"time"
)

// https://github.com/hymkor/go-multiline-ny for multiline support TODO
type Config struct {
	BaseURL             string
	Model               string
	SummaryModel        string // model used for context summarisation; falls back to Model if empty
	SummaryModelTimeout string
	SummaryModelUrl     string
	APIKey              string
	Timeout             time.Duration
	PromptedURL         bool
	PromptedModel       bool
	PromptedAPIKey      bool
	Debug               bool
	DebugLevel          string
	MCPPermissions      map[string]string
	ShowThinking        bool
	// ContextLimit is THE context-management knob N (set with `/ctx set N`):
	// compression triggers at size >= N, mid tool-call the burst ceiling is 2×N,
	// and every compression (in-band trim and offload rebuild) targets at most
	// N/2. 0 disables proactive trimming.
	ContextLimit int
	BlockedTools        string // coma sep of tools name we dont want AI to see and use
	AllowedTools        string // coma sep of regex patterns; when non-empty, ONLY matching tools are visible to the AI (from -allowed-tools)
	MaxTokens           int
	// MaxContextTokens is the endpoint's PHYSICAL context window (llama-server
	// -c / n_ctx). It is NOT a size knob: it never raises the compression target
	// (always N/2, N = ContextLimit), it can only clamp the target DOWN when N/2
	// would not fit in the window, and it bounds the summary token cap. 0 means
	// unknown, in which case ContextLimit stands in as the window proxy. Loaded
	// from MAX_CONTEXT_TOKENS in .aigdotenv.
	MaxContextTokens  int
	MaxRepeatPattern  int
	AutoNudgeDisabled bool
	StallTimeout      time.Duration
	// OffloadContext, when on, replaces the in-band context compression with
	// "offload in memory + restart the window": at the budget the model is asked
	// to summarize the whole conversation via the internal save_context_summary
	// tool, the summary is kept in memory and injected into the rebuilt context,
	// which is reset to the system head + the summary + the last few turns.
	// Toggled with /offload <on|off> and saved under OFFLOAD_CONTEXT. Trigger is
	// the same ContextLimit knob as everything else.
	OffloadContext bool
	// Sampling params are sent in the request body only when > 0; 0 means the
	// field is omitted so the server uses its own default. Set at runtime with
	// /temp, /top-p, /top-k, /min-p and saved to .aigdotenv under the env keys
	// TEMPERATURE, TOP_P, TOP_K and MIN_P.
	Temperature float64 // model temperature
	TopP        float64 // model top_p
	TopK        int     // model top_k
	MinP        float64 // model min_p
	// ReasoningEffort is the thinking level sent as top-level "reasoning_effort"
	// in the request body. Empty means the field is omitted so the server uses
	// the model default. Set at runtime with /effort and saved to .aigdotenv
	// under REASONING_EFFORT. llama-server accepts: none, low, medium, high,
	// xhigh, max; endpoints that reject a level can reset with /effort default.
	ReasoningEffort string
}

type Message struct {
	Role       string      `json:"role"`
	Content    interface{} `json:"content"`
	Thinking   string      `json:"thinking,omitempty"`
	ToolCallID string      `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall  `json:"tool_calls,omitempty"`
	Name       string      `json:"name,omitempty"`
	// Pinned marks a message that survives auto context compression
	// (/ctx pin). Persisted in the history file so pins survive restarts;
	// omitempty keeps it out of old-style histories and out of the wire
	// payload to the LLM endpoint is handled by stripping before send.
	Pinned bool `json:"pinned,omitempty"`
}

// ContentPart is used for multimodal messages (OpenAI/Anthropic standard)
type ContentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}

type ImageURL struct {
	URL string `json:"url"`
}

type TextProcessor struct{}
type ImageProcessor struct{}

// ---------------------------------------------------------------------------
// Streaming response types (OpenAI SSE)
// ---------------------------------------------------------------------------

type Response struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	Choices []struct {
		Delta struct {
			ReasoningContent string     `json:"reasoning_content,omitempty"`
			Content          string     `json:"content"`
			ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Content   string     `json:"content"`
			Role      string     `json:"role"`
			ToolCalls []ToolCall `json:"tool_calls,omitempty"`
		} `json:"message"`
	} `json:"choices"`
}

// ---------------------------------------------------------------------------
// History / context persistence
// ---------------------------------------------------------------------------
type History struct {
	History []Message `json:"history"`
}

// OpenAIModelsResponse represents the top-level list container returned by the API.
type OpenAIModelsResponse struct {
	// Object string         `json:"object"`
	Data []ModelDetails `json:"data"`
}

// ModelDetails represents the extended configuration of an individual model.
type ModelDetails struct {
	ID string `json:"id"`
	// Aliases []string `json:"aliases"`
	// Tags    []string `json:"tags"`
	// Object  string   `json:"object"`
	// OwnedBy string   `json:"owned_by"`
	// Created        UnixTime     `json:"created"`
	Status       StatusInfo   `json:"status"`
	Architecture Architecture `json:"architecture"`
	// NeedDownload bool         `json:"need_download"`
}

// StatusInfo captures the current state, command-line arguments, and preset name.
type StatusInfo struct {
	// Value string `json:"value"`
	// Args   []string `json:"args"`
	Preset string `json:"preset"`
}

// Architecture specifies the media modalities supported by the system.
type Architecture struct {
	InputModalities  []string `json:"input_modalities"`
	OutputModalities []string `json:"output_modalities"`
}
