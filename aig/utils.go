package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"mime"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/joho/godotenv"
	u "github.com/sunshine69/golang-tools/utils"
)

// Qwen response this and stop!
var aiRestResponsePtn = regexp.MustCompile(`Now I need to|I can|Let me|\<\/think\>`)

// gemma4 when stuck READY!!!!! CALLING!!!!!!!!!!!!!!!!!!!!!!!!!!!!! DONE!!!!!!!!!
var aiThoughtBecomeMentalPtn = regexp.MustCompile(`([\!]{4,})`)
var sentencesWhenAILoop []string = []string{"Let me do this now", "going in circles.", "You're right - I need to stop analyzing and start making changes"}
var countSentencesWhenAILoop = 0

var randomSentenceCount = 0
var randomSentence = ""

func loadDotEnv() {
	fmt.Fprintf(os.Stderr, "Loading config from homeDir: %s\n", homeDir)
	homeEnv, _ := godotenv.Read(homeDir + "/.aigdotenv")
	for k, v := range homeEnv {
		// The .aigdotenv is the persisted baseline, but it must not clobber a
		// value that is already present in the process environment (a real shell
		// export, or anything set before config load). Those take precedence, so
		// we only fill in keys that are not set yet. Command-line options are
		// applied later (in the command loop / persistConfigParam) and therefore
		// win over everything here.
		if _, exists := os.LookupEnv(k); exists {
			continue
		}
		if err := os.Setenv(k, v); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
		}
	}
}

// Input like 3-5 or -1--5 return slice index - if negative return from the right end
func ParseRangeFromInputString(s string) (int, int, bool) {
	// Look for a hyphen that isn't the first character (to allow negative numbers)
	for i := 1; i < len(s); i++ {
		if s[i] == '-' {
			leftStr := s[:i]
			rightStr := s[i+1:]
			l, errL := strconv.Atoi(leftStr)
			r, errR := strconv.Atoi(rightStr)
			if errL == nil && errR == nil {
				return l, r, true
			}
		}
	}
	// If no range separator found, try parsing as a single integer
	val, err := strconv.Atoi(s)
	if err == nil {
		return val, val, true
	}
	return 0, 0, false
}

// ensureURLScheme prepends "http://" when the URL has no http:// or https://
// prefix, so "/url localhost:8080/v1" or "/url example.com" works without
// typing the protocol. Already-prefixed (or other-scheme) URLs are returned
// trimmed but unchanged.
func ensureURLScheme(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return raw
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return s
	}
	return "http://" + s
}

// ---- file_processors.go (replace the relevant functions) ----

// TextProcessor now returns []ContentPart instead of a raw string.
func (p *TextProcessor) Process(path string) ([]ContentPart, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := fmt.Sprintf("Reference File Content (%s):\n```\n%s\n```\n", filepath.Base(path), string(content))
	return []ContentPart{
		{Type: "text", Text: text},
	}, nil
}

// ImageProcessor already returned []ContentPart — signature now matches.
func (p *ImageProcessor) Process(path string) ([]ContentPart, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	mimeType := mime.TypeByExtension(filepath.Ext(path))
	if mimeType == "" {
		mimeType = "image/jpeg"
	}

	base64Data := base64.StdEncoding.EncodeToString(content)
	dataURL := fmt.Sprintf("data:%s;base64,%s", mimeType, base64Data)

	return []ContentPart{
		{Type: "text", Text: fmt.Sprintf("Attached image: %s", filepath.Base(path))},
		{Type: "image_url", ImageURL: &ImageURL{URL: dataURL}},
	}, nil
}

// FileProcessor interface — update the signature here too.
type FileProcessor interface {
	Process(path string) ([]ContentPart, error)
}

// inlineGlobLimit caps how many files a regex file:// pattern may expand to.
const inlineGlobLimit = 10

// resolveInlinePath expands a file:// token into a list of concrete file paths.
//
// It first tries <path> as a plain file. If that fails, <path> is treated as a
// Go regexp pattern matched against entries of a directory: the directory is
// the path part of <path> (defaulting to the current working directory when
// absent), and the last path element is compiled as a regexp. Entries whose
// names match are collected (sorted) and returned, capped at inlineGlobLimit.
func resolveInlinePath(path string) ([]string, error) {
	if fi, err := os.Stat(path); err == nil && !fi.IsDir() {
		return []string{path}, nil
	}

	var dir, pattern string
	if fi, err := os.Stat(path); err == nil && fi.IsDir() {
		// path is a directory: match every entry inside it.
		dir, pattern = path, "."
	} else {
		dir, pattern = filepath.Split(filepath.Clean(path))
		if dir == "" {
			dir = "."
		}
	}

	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("not a valid file path nor a regexp pattern: %w", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("cannot read directory %q: %w", dir, err)
	}

	var matches []string
	for _, e := range entries {
		if re.MatchString(e.Name()) {
			matches = append(matches, filepath.Join(dir, e.Name()))
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("no files matched pattern %q", path)
	}
	sort.Strings(matches)

	if len(matches) > inlineGlobLimit {
		fmt.Fprintf(os.Stderr, "⚠️  Pattern %s matched %d files; only the first %d will be loaded.\n", path, len(matches), inlineGlobLimit)
		matches = matches[:inlineGlobLimit]
	}
	return matches, nil
}

// processFile always returns []ContentPart now.
func processFile(path string) ([]ContentPart, error) {
	return getFileProcessor(path).Process(path)
}

// Marker

func getFileProcessor(path string) FileProcessor {
	ext := filepath.Ext(path)
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return &ImageProcessor{}
	default:
		return &TextProcessor{}
	}
}

var (
	history              []Message
	historyLoaded        bool = false
	homeDir              string
	config               *Config
	currentContextPath   string
	// configDirGiven records whether a config directory was supplied on the
	// command line (the /configdir command). When it is set, the session is
	// persisted to that directory: the .aigdotenv settings and the .aig/ context
	// file are saved on exit. Without it nothing is persisted to disk (one-shot
	// runs stay ephemeral), matching the original behaviour.
	configDirGiven bool
	repeatedPatternCount int
	// Global MCP client (single active connection)
	activeMCP *ResilientMCPClient
)

func init() {
	var err error
	homeDir, err = os.Getwd()
	if err == nil {
		if exist, err := u.FileExists(filepath.Join(homeDir, ".aigdotenv")); err != nil || !exist {
			homeDir, _ = os.UserHomeDir()
		}
	} else {
		homeDir, _ = os.UserHomeDir()
	}
}

// resolveConfigDir scans os.Args for a config directory given on the command
// line and, when found, switches the process to use it as homeDir BEFORE any
// config or context is read. It returns the config directory ("" when none was
// given) so the caller can decide whether the session must be persisted.
//
// Both the command form "/configdir <dir>" (the leading slash consumed by the
// token that follows) and "/configdir dir://<dir>" are accepted. The token is
// consumed so the rest of the argument parsing never sees it — otherwise
// handleCommand would run /configdir a second time and re-load config/context
// a second time. When a directory is supplied, configDirGiven is set to true
// so the session (settings + context file) is saved to that directory on exit.
func resolveConfigDir() string {
	args := os.Args
	for i, arg := range args {
		rest, ok := strings.CutPrefix(arg, "/configdir")
		if !ok {
			continue
		}
		var dir string
		if t := strings.TrimSpace(rest); t != "" && !strings.HasPrefix(t, "/") {
			// "/configdir=<dir>" — the value is glued to the command in this
			// same token (starts with "=" or another non-slash char).
			dir = strings.TrimPrefix(t, "=")
			// Consume this token so handleCommand never sees /configdir again.
			args = append(args[:i], args[i+1:]...)
		} else if i+1 < len(args) {
			// "/configdir <dir>" — the value is the next token. Remove both the
			// command token and its value so neither is re-processed later.
			dir = args[i+1]
			args = append(args[:i], args[i+2:]...)
		} else {
			fmt.Fprintln(os.Stderr, "❌ /configdir requires a value")
			os.Exit(1)
		}
		dir = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(dir), "dir://"))
		if dir == "" {
			fmt.Fprintln(os.Stderr, "❌ /configdir requires a non-empty directory")
			os.Exit(1)
		}
		expanded, err := expandHomeDir(dir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ Could not resolve config dir %q: %v\n", dir, err)
			os.Exit(1)
		}
		absPath, err := filepath.Abs(expanded)
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ Could not resolve config dir %q: %v\n", dir, err)
			os.Exit(1)
		}
		if err := os.MkdirAll(absPath, 0755); err != nil {
			fmt.Fprintf(os.Stderr, "❌ Could not create config dir %q: %v\n", absPath, err)
			os.Exit(1)
		}
		homeDir = absPath
		configDirGiven = true
		os.Args = args
		return absPath
	}
	return ""
}

func saveHistoryToFile(history []Message, index int, filename string) error {
	if index >= len(history) {
		return fmt.Errorf("history empty or index is not > len of history")
	}
	if index == -1 {
		return os.WriteFile(filename, u.JsonDumpByte(history, ""), 0o644)
	}

	msg := history[index-1]
	switch v := msg.Content.(type) {
	case string:
		if err := os.WriteFile(filename, []byte(v), 0o644); err != nil {
			return err
		}
	default:
		fmt.Fprintln(os.Stderr, "[INFO] skip saving non text content")
	}
	if msg.Thinking != "" {
		return os.WriteFile(filename+".think", []byte(msg.Thinking), 0o644)
	}
	return nil
}

func sanitizeString(s string) string {
	sanitized := make([]rune, 0, len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			sanitized = append(sanitized, r)
		} else {
			sanitized = append(sanitized, '_')
		}
	}
	return string(sanitized)
}

// generateContextName builds a context file name from a base string.
// Format: <timestamp>_<safeBase>.json  (e.g. 20250101-120000_hello_world.json)
func generateContextName(base string) string {
	safeBase := sanitizeString(base)
	if len(safeBase) > 30 {
		safeBase = safeBase[:30]
	}
	timestamp := time.Now().Format("20060102-150405")
	return fmt.Sprintf("%s_%s.json", timestamp, safeBase)
}

// saveHistoryOf writes msgs to the current context file. Persisting the slice
// that was handed in — rather than the package-level history — is what lets a
// caller save its own local copy (see commitInterruptedTurn).
func saveHistoryOf(msgs []Message) error {
	if currentContextPath == "" {
		return fmt.Errorf("no context path set — cannot save history")
	}
	dir := filepath.Dir(currentContextPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	h := History{History: msgs}
	data, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(currentContextPath, data, 0600)
}

func saveHistory() error {
	return saveHistoryOf(history)
}

// getLatestContextPath returns the path to the most recent context file
// (by embedded timestamp) in the .aig directory, regardless of model.
func getLatestContextPath() string {
	dir := filepath.Join(homeDir, ".aig")
	files, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var latestPath string
	var latestTime int64
	for _, f := range files {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		parts := strings.Split(f.Name(), "_")
		if len(parts) < 2 {
			continue
		}
		if t, err := time.Parse("20060102-150405", parts[0]); err == nil {
			if t.Unix() > latestTime {
				latestTime = t.Unix()
				latestPath = filepath.Join(dir, f.Name())
			}
		}
	}
	return latestPath
}

func printHistory(history []Message) {
	fmt.Fprintln(os.Stderr, "✅ Chat History (Current Session):")
	const maxContentLen = 100
	const maxThinkLen = 50

	for i, msg := range history {
		role := "User"
		switch msg.Role {
		case "assistant":
			role = "AI"
		case "tool":
			role = "Tool"
		}

		var displayContent string
		switch v := msg.Content.(type) {
		case string:
			displayContent = v
		case []ContentPart:
			displayContent = "[Multimodal Content]"
		case map[string]any:
			displayContent = "[Structured Content]"
		default:
			displayContent = "[Non-text Content]"
		}

		if len(msg.ToolCalls) > 0 {
			names := make([]string, 0, len(msg.ToolCalls))
			for _, tc := range msg.ToolCalls {
				names = append(names, tc.Function.Name)
			}
			displayContent = fmt.Sprintf("[Tool calls: %s]", strings.Join(names, ", "))
		}

		if utf8.RuneCountInString(displayContent) > maxContentLen {
			runes := []rune(displayContent)
			displayContent = string(runes[:maxContentLen-3]) + "..."
		}

		if msg.Thinking != "" {
			thinkPreview := strings.ReplaceAll(msg.Thinking, "\n", " ")
			if utf8.RuneCountInString(thinkPreview) > maxThinkLen {
				runes := []rune(thinkPreview)
				thinkPreview = string(runes[:maxThinkLen-3]) + "..."
			}
			fmt.Fprintf(os.Stderr, " %d [%s]: 🤔 %s | 💬 %s\n", i+1, role, thinkPreview, displayContent)
		} else {
			fmt.Fprintf(os.Stderr, " %d [%s]: 💬 %s\n", i+1, role, displayContent)
		}
	}
}

// ---------------------------------------------------------------------------
// Shell command helper
// ---------------------------------------------------------------------------

func runSystemCommand(cmdStr string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if strings.Contains(cmdStr, "&&") || strings.Contains(cmdStr, "||") || strings.Contains(cmdStr, ";") {
		fmt.Fprintln(os.Stderr, "⚠️  Command contains forbidden operators (&&, ||, or ;)")
		return
	}

	cmd := exec.CommandContext(ctx, "sh", "-c", cmdStr)
	o, err := u.RunSystemCommandV3(cmd, true)

	if ctx.Err() == context.DeadlineExceeded {
		fmt.Fprintln(os.Stderr, "⚠️ Command timed out after 30s")
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ Command failed: %v\nStderr: %s\n", err, o)
		return
	}
	fmt.Fprintf(os.Stderr, "✅ Output:\n%s\n", o)
}

// ---------------------------------------------------------------------------
// Config management
// ---------------------------------------------------------------------------

// envFloat / envInt read an optional numeric .aigdotenv variable. Missing or
// unparseable values yield 0, which for the sampling params means "don't send
// the field, let the server use its default".
func envFloat(name string) float64 {
	if v := os.Getenv(name); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return 0
}

func envInt(name string) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return 0
}

// reasoningEffortAliases maps what the user types with /effort to a level name
// sent as top-level "reasoning_effort" on /v1/chat/completions. llama.cpp
// accepts none, low, medium, high, xhigh, max; xhigh and max pass through
// verbatim (endpoints that do not know them answer 400 — /effort default
// resets). Other near-miss spellings fold into the nearest level. Unrecognised
// values are rejected.
var reasoningEffortAliases = map[string]string{
	"none":    "none",
	"off":     "none",
	"false":   "none",
	"minimal": "low",
	"min":     "low",
	"low":     "low",
	"medium":  "medium",
	"med":     "medium",
	"mid":     "medium",
	"high":    "high",
	"xhigh":   "xhigh",
	"extra":   "xhigh",
	"max":     "max",
}

// normalizeReasoningEffort lower-cases and maps a /effort argument to a level
// Strata accepts. "" means "don't send reasoning_effort at all, let the server
// use the model default" (which is high for Qwen3.8-Flash-Next). ok is false
// for values we do not recognise.
func normalizeReasoningEffort(v string) (string, bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	switch v {
	case "", "default", "server", "model", "reset", "clear":
		return "", true
	}
	if lvl, ok := reasoningEffortAliases[v]; ok {
		return lvl, true
	}
	return "", false
}

func saveConfig() {
	if config == nil {
		return
	}
	dotEnvPath := filepath.Join(homeDir, ".aigdotenv")
	envVars := make(map[string]string)
	if data, err := os.ReadFile(dotEnvPath); err == nil {
		lines := strings.Split(string(data), "\n")
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			parts := strings.SplitN(line, "=", 2)
			if len(parts) == 2 {
				envVars[parts[0]] = parts[1]
			}
		}
	}

	changed := false
	if config.BaseURL != "" && config.BaseURL != "https://api.openai.com/v1/chat/completions" {
		envVars["OPENAI_URL"] = config.BaseURL
		changed = true
	}
	if config.Model != "" && config.Model != "gpt-3.5-turbo" {
		envVars["OPENAI_MODEL"] = config.Model
		changed = true
	}
	if config.APIKey != "" {
		envVars["OPENAI_API_KEY"] = config.APIKey
		changed = true
	} else if _, exists := envVars["OPENAI_API_KEY"]; exists {
		// The key was cleared (e.g. via /apikey clear) — drop the stale line so
		// the dotenv stays single-source.
		delete(envVars, "OPENAI_API_KEY")
		changed = true
	}
	if config.Timeout != 45*time.Minute {
		envVars["TIMEOUT"] = config.Timeout.String()
		changed = true
	}
	if config.SummaryModelTimeout != "" {
		envVars["SUMMARY_MODEL_TIMEOUT"] = config.SummaryModelTimeout
		changed = true
	}
	if config.Debug {
		envVars["DEBUG"] = "on"
		if config.DebugLevel != "" {
			envVars["DEBUG_LEVEL"] = config.DebugLevel
		}
		changed = true
	} else if _, exists := envVars["DEBUG"]; exists {
		// Debug was previously persisted — clear it so it stays off.
		delete(envVars, "DEBUG")
		delete(envVars, "DEBUG_LEVEL")
		changed = true
	}
	if config.ShowThinking {
		envVars["SHOW_THINKING"] = "on"
	} else {
		envVars["SHOW_THINKING"] = "off"
	}
	if config.BlockedTools != "" {
		envVars["BLOCKED_TOOLS"] = config.BlockedTools
	}
	if config.ContextLimit > 0 {
		envVars["CONTEXT_LIMIT"] = strconv.Itoa(config.ContextLimit)
		changed = true
	} else if _, exists := envVars["CONTEXT_LIMIT"]; exists {
		// /ctx off — clear it so it stays off after restart.
		delete(envVars, "CONTEXT_LIMIT")
		changed = true
	}
	if config.AutoNudgeDisabled {
		envVars["AUTONUDGE_DISABLED"] = "on"
		changed = true
	} else if _, exists := envVars["AUTONUDGE_DISABLED"]; exists {
		delete(envVars, "AUTONUDGE_DISABLED")
		changed = true
	}
	if config.OffloadContext {
		envVars["OFFLOAD_CONTEXT"] = "on"
		changed = true
	} else if _, exists := envVars["OFFLOAD_CONTEXT"]; exists {
		delete(envVars, "OFFLOAD_CONTEXT")
		changed = true
	}
	if config.SummaryModel != "" {
		envVars["SUMMARY_MODEL"] = config.SummaryModel
		changed = true
	}
	if config.SummaryModelUrl != "" {
		envVars["SUMMARY_MODEL_URL"] = config.SummaryModelUrl
		changed = true
	}
	// MAX_TOKENS is no longer persisted: CONTEXT_LIMIT (/ctx set) is the only
	// knob. Drop any legacy line so the dotenv stays single-source.
	if _, exists := envVars["MAX_TOKENS"]; exists {
		delete(envVars, "MAX_TOKENS")
		changed = true
	}
	// Sampling params: persisted so they survive a restart. 0 means "server
	// default" — in that case any previously stored value is cleared.
	for _, p := range []struct {
		key string
		val float64
	}{
		{"TEMPERATURE", config.Temperature},
		{"TOP_P", config.TopP},
		{"TOP_K", float64(config.TopK)},
		{"MIN_P", config.MinP},
	} {
		if p.val > 0 {
			envVars[p.key] = strconv.FormatFloat(p.val, 'g', -1, 64)
			changed = true
		} else if _, exists := envVars[p.key]; exists {
			delete(envVars, p.key)
			changed = true
		}
	}
	// Reasoning effort: a string. Empty means "omit the field", so a previously
	// stored value is cleared.
	if config.ReasoningEffort != "" {
		envVars["REASONING_EFFORT"] = config.ReasoningEffort
		changed = true
	} else if _, exists := envVars["REASONING_EFFORT"]; exists {
		delete(envVars, "REASONING_EFFORT")
		changed = true
	}
	if !changed {
		return
	}
	for name, perm := range config.MCPPermissions {
		if perm != "" {
			envVars["MCP_PERM_"+name] = perm
		}
	}

	var sb strings.Builder
	for k, v := range envVars {
		sb.WriteString(fmt.Sprintf("%s=%s\n", k, v))
	}
	if err := os.WriteFile(dotEnvPath, []byte(sb.String()), 0600); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: Could not save config to %s: %v\n", dotEnvPath, err)
	} else {
		fmt.Fprintf(os.Stderr, "✅ Configuration saved to %s/.aigdotenv", homeDir)
	}
}

// isWriteTool checks if a tool name implies a modification/destructive action.
func isWriteTool(name string) bool {
	name = strings.ToLower(name)
	writeKeywords := []string{
		"write", "create", "delete", "remove", "update", "edit",
		"post", "put", "patch", "exec", "run", "shell", "mkdir", "rm",
	}
	for _, kw := range writeKeywords {
		if strings.Contains(name, kw) {
			return true
		}
	}
	return false
}

// getEffectivePermission returns the user-defined permission or the default.
func getEffectivePermission(name string, config *Config) string {
	// 1. Check if explicitly set
	if perm, ok := config.MCPPermissions[name]; ok {
		return perm
	}
	// 2. Fallback to defaults
	if isWriteTool(name) {
		return "ask"
	}
	return "auto"
}

func promptForMissingConfig(config *Config) {
	reader := bufio.NewReader(os.Stdin)
	needsURL := config.BaseURL == ""
	needsModel := config.Model == ""
	needsAPIKey := config.APIKey == ""

	if !needsURL && !needsModel && !needsAPIKey {
		return
	}

	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, "🤖 AI Chat CLI needs configuration")
	fmt.Fprintln(os.Stderr, "We'll help you set up your OpenAI API credentials.")
	fmt.Fprintln(os.Stderr)

	if needsURL {
		fmt.Fprintf(os.Stderr, "API URL [%s]: ", config.BaseURL)
		if input, _ := reader.ReadString('\n'); strings.TrimSpace(input) != "" {
			config.BaseURL = strings.TrimSpace(input)
			config.PromptedURL = true
		}
	}

	if needsModel {
		fmt.Fprintf(os.Stderr, "Model [%s]: ", config.Model)
		if input, _ := reader.ReadString('\n'); strings.TrimSpace(input) != "" {
			config.Model = strings.TrimSpace(input)
			config.PromptedModel = true
		}
	}

	if needsAPIKey {
		fmt.Fprintf(os.Stderr, "API Key (will not be displayed). If no need type anything and hit enter: ")
		apiKey, _ := reader.ReadString('\n')
		apiKey = strings.TrimSpace(string(apiKey))
		if apiKey != "" {
			config.APIKey = apiKey
			config.PromptedAPIKey = true
		}
	}

	fmt.Fprintln(os.Stderr)
	if needsURL || needsModel || needsAPIKey {
		saveConfig()
		fmt.Fprintln(os.Stderr, "✅ Configuration saved to ~/.aigdotenv")
		fmt.Fprintln(os.Stderr)
	}
}

func loadConfig() *Config {
	loadDotEnv()
	c := Config{
		BaseURL:             os.Getenv("OPENAI_URL"),
		Model:               os.Getenv("OPENAI_MODEL"),
		SummaryModel:        os.Getenv("SUMMARY_MODEL"),
		SummaryModelUrl:     os.Getenv("SUMMARY_MODEL_URL"),
		SummaryModelTimeout: u.Getenv("SUMMARY_MODEL_TIMEOUT", "60s"),
		APIKey:              os.Getenv("OPENAI_API_KEY"),
		Timeout:             45 * time.Minute,
		PromptedURL:         false,
		PromptedModel:       false,
		PromptedAPIKey:      false,
		MCPPermissions:      make(map[string]string),
		ShowThinking:        os.Getenv("SHOW_THINKING") == "" || os.Getenv("SHOW_THINKING") == "on",
		BlockedTools:        os.Getenv("BLOCKED_TOOLS"),
		Debug:               os.Getenv("DEBUG") == "on",
		DebugLevel:          os.Getenv("DEBUG_LEVEL"),
		MaxTokens:           0, // payload cap; derived from CONTEXT_LIMIT below
		MaxRepeatPattern:    10,
		AutoNudgeDisabled:   os.Getenv("AUTONUDGE_DISABLED") == "on",
		OffloadContext:      os.Getenv("OFFLOAD_CONTEXT") == "on",
		StallTimeout:        u.Must(time.ParseDuration("45s")),
		Temperature:         envFloat("TEMPERATURE"),
		TopP:                envFloat("TOP_P"),
		TopK:                envInt("TOP_K"),
		MinP:                envFloat("MIN_P"),
	}

	// A hand-edited .aigdotenv can hold a level the server would reject with a
	// 400, so validate it on load and fall back to the model default.
	effort, effortOK := normalizeReasoningEffort(os.Getenv("REASONING_EFFORT"))
	if !effortOK {
		fmt.Fprintf(os.Stderr, "⚠️  Ignoring unknown REASONING_EFFORT=%q (use none, low, medium, high or empty)\n", os.Getenv("REASONING_EFFORT"))
	}
	c.ReasoningEffort = effort

	if timeoutStr := os.Getenv("TIMEOUT"); timeoutStr != "" {
		if d, err := time.ParseDuration(timeoutStr); err == nil {
			c.Timeout = d
		} else if seconds, err := strconv.Atoi(timeoutStr); err == nil {
			c.Timeout = time.Duration(seconds) * time.Second
		}
	}

	if c.BaseURL == "" {
		c.BaseURL = "https://api.openai.com/v1/chat/completions"
	}
	if c.Model == "" {
		c.Model = "qwen3.6"
	}

	// (MaxTokens budget derivation moved below the .aigdotenv load — see
	// after the parse loop, since ContextLimit is read there.)

	if strings.Contains(c.BaseURL, "localhost:11434") || strings.Contains(c.BaseURL, "localhost:4333") {
		if c.Model == "" {
			c.Model = "llama3"
		}
	}

	if len(os.Args) == 1 {
		promptForMissingConfig(&c)
	}

	// Transform config data type example, where in dotenv value is just string but config type is different
	dotEnvPath := filepath.Join(homeDir, ".aigdotenv")
	fmt.Fprintf(os.Stderr, "Load config from %s\n", dotEnvPath)
	if data, err := os.ReadFile(dotEnvPath); err == nil {
		lines := strings.Split(string(data), "\n")
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			parts := strings.SplitN(line, "=", 2)
			if len(parts) == 2 {
				key, val := parts[0], parts[1]
				if strings.HasPrefix(key, "MCP_PERM_") {
					toolName := strings.TrimPrefix(key, "MCP_PERM_")
					c.MCPPermissions[toolName] = val
				}
				if key == "CONTEXT_LIMIT" {
					if n, err := strconv.Atoi(val); err == nil {
						c.ContextLimit = n
					}
				}
				if key == "MAX_CONTEXT_TOKENS" {
					if n, err := strconv.Atoi(val); err == nil && n > 0 {
						c.MaxContextTokens = n
					}
				}
			}
		}
	}

	// MaxTokens is only the API payload's output cap; it always follows the
	// single ContextLimit setting (/ctx set). A legacy MAX_TOKENS line in the
	// dotenv is ignored — CONTEXT_LIMIT is the one knob.
	c.MaxTokens = c.ContextLimit
	if c.MaxTokens <= 0 {
		c.MaxTokens = 50000
	}

	return &c
}

// Handle buggy llama-server not to populate tool call with Qwen model
func parseRawXmlTools(rawText string) []ToolCall {
	var toolCalls []ToolCall

	// 1. Regex to isolate individual <tool_call>...</tool_call> wrappers
	toolCallBlockRegex := regexp.MustCompile(`<tool_call>([\s\S]*?)</tool_call>`)
	funcRegex := regexp.MustCompile(`<function=([^>]+)>`)
	paramRegex := regexp.MustCompile(`<parameter=([^>]+)>\s*([\s\S]*?)\s*</parameter>`)

	// Find all distinct tool call blocks in the accumulated text
	blocks := toolCallBlockRegex.FindAllStringSubmatch(rawText, -1)

	for i, block := range blocks {
		if len(block) < 2 {
			continue
		}
		innerContent := block[1]

		// Extract the function name (e.g., read_file)
		funcMatch := funcRegex.FindStringSubmatch(innerContent)
		if len(funcMatch) < 2 {
			continue
		}

		tc := ToolCall{
			Index: i,
			Type:  "function",
		}
		tc.Function.Name = strings.TrimSpace(funcMatch[1])

		// Extract all individual parameters inside this specific block
		pMatches := paramRegex.FindAllStringSubmatch(innerContent, -1)
		paramMap := make(map[string]interface{})

		for _, pMatch := range pMatches {
			if len(pMatch) >= 3 {
				key := strings.TrimSpace(pMatch[1])
				val := strings.TrimSpace(pMatch[2])
				paramMap[key] = val
			}
		}

		// Convert the parameters map into a valid JSON string for your tool executor
		jsonBytes, _ := json.Marshal(paramMap)
		tc.Function.Arguments = string(jsonBytes)

		toolCalls = append(toolCalls, tc)
	}

	return toolCalls
}

func expandHomeDir(path string) (string, error) {
	// Return as-is if it doesn't start with a tilde
	if !strings.HasPrefix(path, "~") {
		return path, nil
	}

	// Only expand if it is exactly "~" or starts with "~/" (or "~\")
	if path != "~" && !strings.HasPrefix(path, "~"+string(filepath.Separator)) {
		return path, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}

	// Handle the edge case where path is just "~"
	if path == "~" {
		return home, nil
	}

	// Join the home directory with everything after the "~/"
	return filepath.Join(home, path[2:]), nil
}

// SentencePosition defines where to pull the sentence from.
type SentencePosition string

const (
	Beginning SentencePosition = "beginning"
	Middle    SentencePosition = "middle"
	Last      SentencePosition = "last"
	Random    SentencePosition = "random"
)

// getSentencesAtPosition splits the input text into sentences and returns the ones at the given positions.
// Position can be:
//   - A single 0-based index (e.g., "0", "5") → returns that one sentence
//   - Comma-separated indices (e.g., "1,3" or "-1,-2") → returns those specific sentences
//   - "-1" → returns the last sentence; "-2" → second-to-last, etc.
//   - "rand" → returns a random sentence from the text
func getSentencesAtPosition(text string, position string) ([]string, error) {
	// Split into sentences: split on ". ", "! ", "? " or end-of-string followed by punctuation.
	re := regexp.MustCompile(`(?s)([^.!?]+[.!?])\s*`)
	matches := re.FindAllStringSubmatch(text, -1)

	var sentences []string
	for _, m := range matches {
		s := strings.TrimSpace(m[1])
		if len(s) > 0 {
			sentences = append(sentences, s)
		}
	}

	if len(sentences) == 0 {
		return []string{}, fmt.Errorf("no sentences found in text")
	}

	pos := strings.TrimSpace(position)

	// "rand" → random sentence
	if pos == "rand" {
		idx := rand.IntN(len(sentences))
		return []string{sentences[idx]}, nil
	}

	// Parse positions (supports comma-separated list like "1,3" or "-1,-2")
	var indices []int
	for _, part := range strings.Split(pos, ",") {
		p := strings.TrimSpace(part)
		idx, err := strconv.Atoi(p)
		if err != nil {
			return []string{}, fmt.Errorf("invalid position %q: %w", p, err)
		}

		var actualIdx int
		if idx < 0 {
			actualIdx = len(sentences) + idx
			if actualIdx < 0 || actualIdx >= len(sentences) {
				return []string{}, fmt.Errorf("position %d out of range (text has %d sentences)", idx, len(sentences))
			}
		} else if idx >= len(sentences) {
			return []string{}, fmt.Errorf("position %d out of range (text has %d sentences)", idx, len(sentences))
		} else {
			actualIdx = idx
		}
		indices = append(indices, actualIdx)
	}

	var result []string
	for _, i := range indices {
		result = append(result, sentences[i])
	}
	return result, nil
}

// GetSentence extracts a sentence from a paragraph based on the requested position.
func GetSentence[P SentencePosition | int](paragraph string, pos P, oldSentences ...[]string) (string, int) {
	// Split paragraph by common sentence terminators.
	var rawSentences []string
	if len(oldSentences) > 1 {
		rawSentences = oldSentences[0]
	} else {
		rawSentences = strings.FieldsFunc(paragraph, func(r rune) bool {
			return r == '.' || r == '!' || r == '?'
		})
	}
	// Clean up whitespace and filter out empty strings.
	var sentences []string
	for _, s := range rawSentences {
		trimmed := strings.TrimSpace(s)
		if trimmed != "" {
			// Find original punctuation in the paragraph to append it back.
			idx := strings.Index(paragraph, trimmed) + len(trimmed)
			if idx < len(paragraph) {
				trimmed += string(paragraph[idx])
			}
			sentences = append(sentences, trimmed)
		}
	}

	// Return empty if no valid sentences are found.
	numSentences := len(sentences)
	if numSentences == 0 {
		return "", numSentences
	}

	var index int
	switch v := any(pos).(type) {
	case SentencePosition:
		switch v {
		case Beginning:
			index = 0
		case Middle:
			index = numSentences / 2
		case Last:
			index = numSentences - 1
		case Random:
			index = rand.IntN(numSentences)
		default:
			index = numSentences - 1 // Default fallback to last sentence.
		}
	case int:
		if v < numSentences && v >= 0 {
			index = v
		} else {
			fmt.Fprintf(os.Stderr, "[WARN] index value out of range. Set to the last sentence %v\n", v)
			index = numSentences - 1
		}
	default:
		fmt.Fprintf(os.Stderr, "[ERROR] wrong type for %v\n", pos)
		return "", numSentences
	}
	return sentences[index], numSentences
}
