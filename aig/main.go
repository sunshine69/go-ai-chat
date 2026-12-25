package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/joho/godotenv"
	"github.com/reeflective/readline"
	u "github.com/sunshine69/golang-tools/utils"
)

var pendingFileContent []ContentPart

// ---------------------------------------------------------------------------
// extractInlineFiles — returns []ContentPart for file content
// ---------------------------------------------------------------------------

func extractInlineFiles(text string) (cleanText string, fileParts []ContentPart) {
	words := strings.Fields(text)
	var kept []string

	for _, w := range words {
		if strings.HasPrefix(w, "file://") {
			path := strings.TrimPrefix(w, "file://")
			paths, err := resolveInlinePath(path)
			if err != nil {
				fmt.Fprintf(os.Stderr, "⚠️  Could not load file %s: %v\n", path, err)
				kept = append(kept, w)
			} else {
				for _, p := range paths {
					parts, err := processFile(p)
					if err != nil {
						fmt.Fprintf(os.Stderr, "⚠️  Could not load file %s: %v\n", p, err)
						continue
					}
					fmt.Fprintf(os.Stderr, "📎 Loaded inline file: %s\n", p)
					fileParts = append(fileParts, parts...)
				}
			}
		} else {
			kept = append(kept, w)
		}
	}

	return strings.Join(kept, " "), fileParts
}

// buildUserMessage assembles the final user message content from:
// 1. Any staged file content (from /add, then clears it)
// 2. Inline file content resolved from file:// tokens
// 3. The user's text
func buildUserMessage(text string, inlineParts []ContentPart) any {
	var allParts []ContentPart

	if len(pendingFileContent) > 0 {
		allParts = append(allParts, pendingFileContent...)
		pendingFileContent = nil
	}

	allParts = append(allParts, inlineParts...)

	if text != "" {
		allParts = append(allParts, ContentPart{Type: "text", Text: text})
	}

	// Collapse to a plain string when everything is text — keeps history simple.
	allText := true
	for _, p := range allParts {
		if p.Type != "text" {
			allText = false
			break
		}
	}
	if allText {
		var sb strings.Builder
		for _, p := range allParts {
			sb.WriteString(p.Text)
		}
		return sb.String()
	}

	return allParts
}

// ---------------------------------------------------------------------------
// Main
// ---------------------------------------------------------------------------

var debugFile *os.File

var (
	version   string // Will hold the version number
	buildTime string // Will hold the build time
)

func printVersionBuildInfo() {
	fmt.Printf("Version: %s\nBuild time: %s\n", version, buildTime)
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		printVersionBuildInfo()
		os.Exit(0)
	}
	_ = godotenv.Load()

	// -jwt-secret is the shared MCP auth secret, and has to be read before any
	// MCP connection exists because that connection is what mints the token.
	// Stripped out of os.Args first so the /command parsing below is unaffected.
	jwtSecret = takeFlag("jwt-secret")

	// -allowed-tools is the client-side allowlist: comma-separated regex patterns,
	// and only tools whose names match are offered to the model. Same mechanism as
	// BLOCKED_TOOLS (/mcpfunc ... block), but inverted, and it wins over any
	// persisted BLOCKED_TOOLS. Read before loadConfig so the override sticks.
	allowedTools := takeFlag("allowed-tools")
	// -h prints help and exits: -h (short), -h all (full: every CLI flag and
	// every REPL command), -h mcp (list MCP tools from the supplied MCP source).
	hasHelpFlag := false
	helpKind := ""
	for i, arg := range os.Args {
		if arg == "-h" || arg == "-help" || arg == "--help" {
			hasHelpFlag = true
			if i+1 < len(os.Args) && !strings.HasPrefix(os.Args[i+1], "-") {
				helpKind = strings.ToLower(os.Args[i+1])
			}
			break
		}
		if strings.HasPrefix(arg, "-h=") {
			hasHelpFlag = true
			helpKind = strings.ToLower(strings.TrimPrefix(arg, "-h="))
			break
		}
	}
	// A config directory given on the command line (/configdir) switches the
	// process to that directory BEFORE any config or context is read, so the
	// settings and the resumable context both come from (and are written back
	// to) that directory. resolveConfigDir consumes the token so the later
	// command loop does not process /configdir a second time.
	resolveConfigDir()
	config = loadConfig()
	if allowedTools != "" {
		config.AllowedTools = allowedTools
	}
	// Before any MCP connection exists: remember whether a secret was supplied
	// so "-h mcp" can tell the user "auth required but no -jwt-secret provided"
	// instead of a bare 401.
	hadJWTFlag = jwtSecret != ""
	// Config must exist before printHelp: "-h mcp" opens an MCP connection and
	// the handshake filters tools against config.AllowedTools/BlockedTools.
	if hasHelpFlag {
		printHelp(helpKind)
		os.Exit(0)
	}
	if config.Debug && debugFile == nil && config.DebugLevel >= "2" {
		debugFile, _ = os.OpenFile("aig_stream_debug.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	}
	defer func() {
		if debugFile != nil {
			debugFile.Close()
		}
	}()

	// Only create the .aig context directory when this run will persist anything
	// (interactive mode, or a non-interactive run with a /configdir). A plain
	// ephemeral one-shot leaves no trace on disk: no .aigdotenv and no .aig/.
	// getLatestContextPath and saveHistoryOf both cope with a missing directory.
	persistsSession := len(os.Args) == 1 || configDirGiven
	if persistsSession {
		aigDir := filepath.Join(homeDir, ".aig")
		_ = os.MkdirAll(aigDir, 0755)
	}

	if sport := os.Getenv("STAT_SERVER_PORT"); sport != "" {
		if _port, err := strconv.Atoi(sport); err == nil {
			statServerPort = _port
		}
	}

	StartStatsServer(statServerPort)

	latestPath := getLatestContextPath()
	if latestPath != "" {
		if err := loadHistory(latestPath, &history); err == nil {
			currentContextPath = latestPath
			historyLoaded = true
			fmt.Fprintf(os.Stderr, "🔄 Resumed context: %s\n", filepath.Base(latestPath))
		} else {
			fmt.Fprintf(os.Stderr, "Warning: Could not load context: %v\n", err)
		}
	}

	runMode := ""
	if len(os.Args) == 1 {
		// Standard REPL Mode
		fmt.Fprintln(os.Stderr, "AI Chat CLI - REPL Mode")
		fmt.Fprintln(os.Stderr, "Commands: /new, /add <file>, /r <cmd>, /exit, /history, /m <model>, /url <url> /list, /del <context>, /use <context>, /timeout <dur>, /mcp <spec>, /mcpfunc <func-name> <perm>")
		fmt.Fprintln(os.Stderr, "Use ↑/↓ to navigate history; Ctrl-R to search; type /h to see all.")
		fmt.Fprintln(os.Stderr, "Inline file attachment: include file://<path> anywhere in your message. <path> may be a Go regexp pattern matching multiple files (first 10 used).")
		fmt.Fprintln(os.Stderr, "----------------------------------------")
		if historyLoaded {
			fmt.Fprintf(os.Stderr, "Loaded %d messages from previous session.\n", len(history)/2)
			fmt.Fprintln(os.Stderr, "Type /new to start fresh if desired.")
			fmt.Fprintln(os.Stderr)
		}

		runREPL()
	} else {
		// Non-Interactive Mode
		config.ShowThinking = false
		config.AutoNudgeDisabled = true
		runMode = handleNonInteractive(config)
	}

	// Persist the session when it belongs to a durable config directory:
	//   * interactive mode always persists (to homeDir), and
	//   * non-interactive mode persists only when a /configdir was supplied on
	//     the command line. A plain one-shot (no /configdir) stays ephemeral —
	//     no settings file and no context file are written.
	// runMode == "nonit" means handleNonInteractive ran to completion without
	// dropping into the REPL; it is skipped here because the save is handled by
	// the configDirGiven branch above when relevant.
	shouldSave := runMode != "nonit" || configDirGiven
	if shouldSave {
		saveConfig()
		if currentContextPath != "" {
			if err := saveHistory(); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: Could not save history: %v\n", err)
			}
		}
	}
	if activeMCP != nil {
		activeMCP.Close()
	}
}

// ---------------------------------------------------------------------------
// Non-interactive mode
// ---------------------------------------------------------------------------

func handleNonInteractive(config *Config) (runmode string) {
	runmode = "nonit"
	args := os.Args[1:]
	if len(args) == 0 {
		return
	}

	// doAsk runs a single conversation turn (the body of /ask). It is shared by
	// the /ask branch and the REPL handoff so both behave identically. The
	// returned string reports whether the turn ended the run early (an error or
	// a /repl request); an empty string means "continue".
	doAsk := func(question string) (stop bool) {
		ctx, cancel := context.WithCancel(context.Background())
		sigChan := make(chan os.Signal, 1)
		signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
		go func() {
			<-sigChan
			fmt.Print("\n⏹️  Interrupted. Stopping response...\n")
			cancel()
		}()

		if currentContextPath == "" {
			newContextName := generateContextName(question)
			currentContextPath = filepath.Join(homeDir, ".aig", newContextName)
		}

		userMsg := buildUserMessage(question, nil)

		baseLen := len(history)
		history = append(history, Message{Role: "user", Content: userMsg})
		sessionStats.BeginInteraction()
		ans, thinking, l_history, err := askAI(ctx, *config, history, true)
		sessionStats.EndInteraction()
		signal.Stop(sigChan)
		cancel()

		if err != nil {
			fmt.Fprintf(os.Stderr, "\n❌ End Turn Error: %v\n", err)
			// Ctrl-C here used to discard the question outright. Keep it plus
			// the partial answer/reasoning in the in-memory history so a chained
			// /ask or /repl still sees what was asked; a turn that produced
			// nothing is rolled back so a retry starts clean.
			if turnProducedSomething(ans, thinking, ctx.Err() != nil) {
				commitInterruptedTurn(&history, l_history, ans, thinking, false)
			} else {
				rollbackFailedTurn(&history, l_history, baseLen)
			}
			return true
		}
		history = append(l_history, Message{
			Role:     "assistant",
			Content:  ans,
			Thinking: thinking,
		})
		// Decide on the window askAI actually sent (l_history): when it
		// offloaded mid-turn the rebuilt window is already inside it and
		// must not be compressed a second time. Same rule as the other
		// REPL sites — syncOffloadSession marks it as already offloaded so
		// the compression below cuts in place instead of re-summarizing.
		syncOffloadSession(l_history)
		if shouldTrim(*config, contextSize(l_history), false) {
			fmt.Fprintf(os.Stderr, "📊 History ~%d tokens over budget %d — compressing…\n",
				contextSize(l_history), trimBudget(*config))
			history = trimContext(ctx, *config, l_history)
		} else {
			history = l_history
		}
		return false
	}

	// Scan ahead to find the index of the FIRST terminal command — an ask
	// (/ask, /question, /c, /chat) or /repl. Requirement (3): a non-interactive
	// run must end with an ask, so the question is the real payload of the run
	// and any commands before it are setup. /repl is also a valid terminator: it
	// hands the run off to the interactive shell, so a line like
	//   aig /configdir /tmp/x /n /repl
	// sets things up and then opens the REPL instead of erroring out. We honour
	// the first terminal command and treat everything from there on as its input.
	termIdx := -1
	for k, a := range args {
		if isCommandToken(a) {
			switch baseCmd(a) {
			case "/ask", "/question", "/c", "/chat", "/repl":
				termIdx = k
			}
			if termIdx >= 0 {
				break
			}
		}
	}
	if termIdx < 0 {
		fmt.Fprintln(os.Stderr, "❌ Non-interactive mode requires a final /ask (or /question) command, or /repl to open the shell.")
		fmt.Fprintln(os.Stderr, "   Example: aig /m qwen4 /url http://host:11434 /ask \"hello\"")
		return
	}

	i := 0
	for i < len(args) {
		arg := args[i]

		if !isCommandToken(arg) {
			// A bare (non-command) token before the first /ask is not allowed —
			// arguments must start with /.
			fmt.Fprintf(os.Stderr, "⚠️  Unexpected argument (not a command): %s\n", arg)
			i++
			continue
		}

		cmd := arg
		i++

		// The first terminal command ends the non-interactive part of the run:
		// for an ask, everything from here on is its question; for /repl, hand
		// off to the interactive shell. After an ask the run-mode flag stays
		// "nonit" so main() performs the configdir-gated save; after /repl it is
		// cleared so main() does the interactive-style save instead.
		if termIdx == i-1 {
			switch baseCmd(cmd) {
			case "/repl":
				// Hand off to a standard interactive session. The non-interactive
				// entry point forced ShowThinking off and auto-nudge on; restore
				// the values a plain "aig" (no-arg) run would have so this is a
				// normal REPL and not a special variant.
				config.ShowThinking = os.Getenv("SHOW_THINKING") == "" || os.Getenv("SHOW_THINKING") == "on"
				config.AutoNudgeDisabled = os.Getenv("AUTONUDGE_DISABLED") == "on"
				runREPL()
				runmode = ""
				return
			case "/ask", "/question", "/c", "/chat":
				if i >= len(args) {
					fmt.Fprintln(os.Stderr, "❌ No question provided after", cmd)
					return
				}
				rawQuestion := strings.Join(args[i:], " ")
				i = len(args)
				question, _ := extractInlineFiles(rawQuestion)
				if doAsk(question) {
					return
				}
				continue
			}
		}

		switch cmd {
		case "/exit", "/q":
			// Explicit stop before the terminal command was reached: nothing to
			// do, exit.
			return

		default:
			var cmdArgs []string
			for i < len(args) {
				next := args[i]
				if isCommandToken(next) {
					break
				}
				cmdArgs = append(cmdArgs, next)
				i++
			}
			fullCmd := cmd
			if len(cmdArgs) > 0 {
				fullCmd = cmd + " " + strings.Join(cmdArgs, " ")
			}
			// Every slash command is routed through handleCommand so non-
			// interactive mode supports the same commands as the REPL. The
			// nonInteractive flag tells handleCommand whether to persist as it
			// goes: when a /configdir was supplied the run is a durable scripted
			// session, so we pass false and commands behave exactly as in the
			// REPL (inline saveConfig, /save, /use, /s all work). Without a
			// configdir the run stays ephemeral, so we pass true and nothing is
			// written per command; main() then writes nothing either.
			handleCommand(fullCmd, &history, !configDirGiven)
		}
	}
	return
}

// isCommandToken reports whether a non-interactive argument token is a command
// (starts with "/") rather than a path-like value. "./" and "../" prefixes are
// treated as paths, not commands, matching the original parser.
func isCommandToken(arg string) bool {
	return strings.HasPrefix(arg, "/") && !strings.HasPrefix(arg, "./") && !strings.HasPrefix(arg, "../")
}

// baseCmd returns the command name of a token, dropping any attached argument
// (e.g. "/configdir=." -> "/configdir"). For plain tokens it returns the token.
func baseCmd(token string) string {
	if idx := strings.Index(token, "="); idx > 0 && isCommandToken(token) {
		return token[:idx]
	}
	return token
}

// ---------------------------------------------------------------------------
// REPL — reeflective/readline
// ---------------------------------------------------------------------------

func runREPL() {
	histFile := filepath.Join(homeDir, ".aig_history_lines")

	shell := readline.NewShell()

	// Set the prompt using the correct API: shell.Prompt.Primary takes a func.
	shell.Prompt.Primary(func() string { return "> " })

	// Use the built-in file-backed history source — no custom struct needed.
	hist, err := readline.NewHistoryFromFile(histFile)
	if err != nil {
		// Non-fatal: fall back to in-memory history.
		hist = readline.NewInMemoryHistory()
	}
	shell.History.Add("aig", hist)

	// Set file path completer for commands that accept file arguments TODO fix this
	// shell.Completer = createCompleter()

	runREPLWithShell(&history, shell, histFile)
}

// ---------------------------------------------------------------------------
// Completer
// ---------------------------------------------------------------------------

func createCompleter() completer {
	// Return a function that readline calls for each argument
	return func(line []string, pos int) []string {
		if pos == 0 {
			return nil // nothing to complete on the first arg (command)
		}

		// Get the current arg (line[pos-1]) and the next arg (line[pos])
		// We want to complete line[pos] against files matching the prefix
		prefix := line[pos-1]

		// Expand ~ at the start
		expanded, err := expandHomeDir(prefix)
		if err != nil {
			return nil
		}

		// If the prefix ends with / or is empty, do a directory listing
		if strings.HasSuffix(expanded, "/") || expanded == "~" {
			// Remove trailing slash for glob
			base := strings.TrimSuffix(expanded, "/")
			pattern := filepath.Join(base, "*")
			matches, _ := filepath.Glob(pattern)
			// Sort for consistent results
			sort.Strings(matches)
			// Return only the filename part
			result := make([]string, len(matches))
			for i, m := range matches {
				result[i] = filepath.Base(m)
			}
			return result
		}

		// Otherwise, do a glob for files matching the prefix
		pattern := filepath.Join(filepath.Dir(expanded), "*")
		matches, _ := filepath.Glob(pattern)
		sort.Strings(matches)

		// Filter: only keep matches that start with the expanded prefix
		var filtered []string
		for _, m := range matches {
			if strings.HasPrefix(m, expanded) {
				filtered = append(filtered, m)
			}
		}

		// Return the suffix after the prefix (what readline expects)
		if len(filtered) > 0 {
			suffix := strings.TrimPrefix(filtered[0], expanded)
			return []string{suffix}
		}
		return nil
	}
}

type completer func([]string, int) []string

// runREPLWithShell is the main REPL loop.
func runREPLWithShell(history *[]Message, shell *readline.Shell, histFile string) {
	doTurn := func(ctx context.Context, text string) {
		cleanText, inlineContent := extractInlineFiles(text)
		userMsg := buildUserMessage(cleanText, inlineContent)

		if currentContextPath == "" {
			newContextName := generateContextName(cleanText)
			currentContextPath = filepath.Join(homeDir, ".aig", newContextName)
		}

		// A new turn: the offload one-shot is unspent for it. The window is
		// reconciled again below, right before the end-of-turn compression, so
		// that compression can never spend a SECOND summarize on a window
		// askAI already rebuilt (see offload_oneshot.go).
		beginOffloadTurn()
		baseLen := len(*history)
		*history = append(*history, Message{Role: "user", Content: userMsg})
		sessionStats.BeginInteraction()
		defer sessionStats.EndInteraction()
		ans, thinking, l_history, err := askAI(ctx, *config, *history, false)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			// Ctrl-C must not throw the turn away: keep the question plus whatever
			// the model already said and thought, and save it now so it survives a
			// quit and resume. A failure that produced nothing is rolled back so a
			// retry starts from a clean context.
			if turnProducedSomething(ans, thinking, ctx.Err() != nil) {
				commitInterruptedTurn(history, l_history, ans, thinking, true)
			} else {
				rollbackFailedTurn(history, l_history, baseLen)
			}
			return
		}

		*history = append(l_history, Message{
			Role:     "assistant",
			Content:  ans,
			Thinking: thinking,
		})

		// End-of-turn compression: askAI trims only its own working copy, so the
		// final answer it just appended can push the persisted history past the
		// limit and it would be saved oversized. Check after every turn.
		// The window askAI actually sent (l_history) is the truth — when it
		// offloaded mid-turn the rebuilt window is already inside it, and
		// re-running compression on the appended copy would summarize twice.
		// syncOffloadSession marks that window as already offloaded, so the
		// compression below cuts it in place instead of asking the model for a
		// second summary of the same conversation.
		syncOffloadSession(l_history)
		if shouldTrim(*config, contextSize(l_history), false) {
			fmt.Fprintf(os.Stderr, "📊 History ~%d tokens over budget %d — compressing…\n",
				contextSize(l_history), trimBudget(*config))
			*history = trimContext(ctx, *config, l_history)
		} else {
			*history = l_history
		}

		if err := saveHistory(); err != nil {
			fmt.Fprintf(os.Stderr, "⚠️  Could not save history: %v\n", err)
		}
	}

	for {
		fmt.Fprintln(os.Stderr, ">")
		line, err := shell.Readline()
		if err != nil {
			// io.EOF == Ctrl-D, readline.ErrInterrupt == Ctrl-C
			if errors.Is(err, readline.ErrInterrupt) {
				// Ctrl-C on an empty prompt just drops the line — it should not
				// quit the REPL (the turn above is saved as it is interrupted).
				fmt.Fprintln(os.Stderr)
				continue
			}
			fmt.Fprintln(os.Stderr)
			break
		}

		text := strings.TrimSpace(line)
		if text == "" {
			continue
		}

		if strings.HasPrefix(text, "/") {
			if strings.HasPrefix(text, "/edit") {
				parts := strings.SplitN(text, " ", -1)
				initialMsg := ""
				if len(parts) > 1 {
					if myfile, err := expandHomeDir(parts[1]); err == nil {
						if u.FileExistsV2(myfile) == nil {
							if ctb, err := os.ReadFile(myfile); err == nil {
								initialMsg = string(ctb)
							} else {
								fmt.Fprintf(os.Stderr, "[ERROR] reading file %s\n", parts[1])
								return
							}
						}
					} else {
						idx, err := strconv.Atoi(parts[1])
						if err != nil {
							fmt.Fprintln(os.Stderr, "⚠️ Second arg should be a conversation index number. Run /h to see history.")
						} else {
							msg := (*history)[idx-1]
							switch v := msg.Content.(type) {
							case string:
								initialMsg = v
							default:
								fmt.Fprintln(os.Stderr, "⚠️ skip editing non text content")
							}
						}
					}
				}
				editorText, err := openInEditor(initialMsg)
				if err != nil {
					fmt.Fprintf(os.Stderr, "❌ Editor error: %v\n", err)
					continue
				}
				if strings.TrimSpace(editorText) == "" {
					fmt.Fprintln(os.Stderr, "⚠️  Empty input. Aborting.")
					continue
				}
				ctx, cancel := context.WithCancel(context.Background())
				sigChan := make(chan os.Signal, 1)
				signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
				go func() { <-sigChan; cancel() }()
				doTurn(ctx, editorText)
				signal.Stop(sigChan)
				cancel()
				continue
			}

			if text == "/exit" || text == "/q" {
				return
			}

			if text == "/h" {
				printHistory(*history)
				continue
			}

			handleCommand(text, history, false)
			if config.Debug {
				fmt.Fprintf(os.Stderr, "[DEBUG] config: %v\n", *config)
			}
			continue
		}

		// Non-command: reeflective/readline writes to the history source
		// automatically on successful Readline() return, BUT only non-slash
		// lines reach here anyway. appendHistoryFile is still called so the
		// file stays in sync if NewHistoryFromFile fell back to in-memory.
		appendHistoryFile(histFile, text)

		ctx, cancel := context.WithCancel(context.Background())
		sigChan := make(chan os.Signal, 1)
		signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
		go func() {
			<-sigChan
			fmt.Print("\n⏹️  Interrupted. Stopping response...\n")
			cancel()
		}()

		doTurn(ctx, text)
		signal.Stop(sigChan)
		cancel()
	}
}

// ---------------------------------------------------------------------------
// File management
// ---------------------------------------------------------------------------
func loadSystemMsg(modelname string) *Message {
	currentDir, err := os.Getwd()
	if err != nil {
		currentDir = "."
	}
	userHomeDir, err := os.UserHomeDir()
	if err != nil {
		userHomeDir = "."
	}
	for _, dir := range []string{currentDir, homeDir, userHomeDir} {
		promptfile := filepath.Join(dir, modelname+".system")
		if u.FileExistsV2(promptfile) == nil {
			fmt.Fprintln(os.Stderr, "Loading system message for "+modelname)
			if data, err := os.ReadFile(promptfile); err == nil {
				return &Message{Role: "system", Content: string(data)}
			}
		}
	}
	return &Message{Role: "system", Content: ""}
}

func RemoveSystemMessage(h History) History {
	var o History
	for _, msg := range h.History {
		if msg.Role != "system" {
			o.History = append(o.History, msg)
		}
	}
	return o
}

func loadHistory(filePath string, historyPtr *[]Message) error {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return err
	}
	var h History
	if err := json.Unmarshal(data, &h); err != nil {
		return err
	}
	_msg := []Message{*loadSystemMsg(config.Model)}
	_msg = append(_msg, RemoveSystemMessage(h).History...)
	h.History = _msg
	*historyPtr = h.History
	return nil
}

func appendHistoryFile(filename, line string) error {
	if line == "" || strings.HasPrefix(line, "/") {
		return nil
	}
	f, err := os.OpenFile(filename, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(line + "\n")
	return err
}

// ---------------------------------------------------------------------------
// Command handler
// persistConfigParam stores a numeric config value in the process environment
// and, in interactive mode, in .aigdotenv, so the setting survives a restart.
// In one-shot /ask mode nothing is written to the file.
func persistConfigParam(key, value string, nonInteractive bool) {
	os.Setenv(key, value)
	if !nonInteractive {
		saveConfig()
	}
}

// ---------------------------------------------------------------------------

func handleCommand(text string, history *[]Message, nonInteractive bool) {
	parts := strings.SplitN(text, " ", -1)
	cmd := parts[0]
	arg := ""
	if len(parts) > 1 {
		arg = parts[1]
	}

	switch cmd {

	case "/trimctx":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /trimctx <index> or /trimctx <start-end> or auto or force")
			fmt.Fprintln(os.Stderr, "Example: /trimctx 3-5 or /trimctx -1--3")
			fmt.Fprintln(os.Stderr, "  auto  — compress only when at the /ctx budget (normal auto-trim)")
			fmt.Fprintln(os.Stderr, "  force — deterministic trim to <= maxctx/2, NO AI summarize (backend-overflow recovery)")
			return
		}
		if arg == "auto" {
			// Auto mode compresses only when the context is at the budget
			// (ContextLimit) — the same threshold the automatic trim uses.
			// Below it, use an explicit index/range if you want to cut.
			size := contextSize(*history)
			budget := trimBudget(*config)
			if budget <= 0 || size < budget {
				fmt.Fprintf(os.Stderr, "ℹ️  Context ~%d tokens is under the budget (%d) — /trimctx auto did nothing. Use /trimctx <range> to cut manually.\n", size, budget)
				return
			}
			*history = trimContext(context.TODO(), *config, *history)
			return
		}
		if arg == "force" {
			// Forced deterministic trim — the same routine the backend-overflow
			// recovery path uses: shrink to at most maxctx/2 (or ContextLimit/2
			// when lower), NO AI summarize sub-call, regardless of /offload.
			// Use this when the endpoint is full and you want to reclaim context
			// without asking the model (which the full endpoint would reject).
			size := contextSize(*history)
			*history = trimContext(context.TODO(), *config, *history, forceBackendOverflowTrim())
			fmt.Fprintf(os.Stderr, "✅ Forced trim: ~%d → ~%d tokens\n", size, contextSize(*history))
			return
		}

		start, end, ok := ParseRangeFromInputString(arg)
		if !ok {
			fmt.Fprintln(os.Stderr, "❌ Invalid format. Use <index> or <start-end> (e.g., 3-5-1--3)")
			return
		}

		hLen := len(*history)
		if hLen == 0 {
			fmt.Fprintln(os.Stderr, "ℹ️  History is empty.")
			return
		}

		// Normal conversation indices (same as /h and /ctx): 0 = first
		// message; a negative index counts from the end Python-style
		// (-1 = last message, -n = first), same as ctxResolveIdx.
		absStart, absEnd := start, end
		if absStart < 0 {
			absStart += hLen
		}
		if absEnd < 0 {
			absEnd += hLen
		}

		minIdx, maxIdx := absStart, absEnd
		if absStart > absEnd {
			minIdx, maxIdx = absEnd, absStart
		}

		if minIdx < 0 || maxIdx >= hLen || minIdx > maxIdx {
			fmt.Fprintf(os.Stderr, "❌ Error: indices out of range (valid range: 0-%d)\n", hLen-1)
			return
		}

		removedCount := maxIdx - minIdx + 1
		newHistory := make([]Message, 0, hLen-removedCount)
		newHistory = append(newHistory, (*history)[:minIdx]...)
		newHistory = append(newHistory, (*history)[maxIdx+1:]...)
		*history = newHistory

		fmt.Fprintf(os.Stderr, "✂️  Removed %d messages (indices %d to %d).\n", removedCount, minIdx, maxIdx)

	case "/ctx":
		// Full command text so sub-args may contain spaces (e.g. search regex).
		handleCtxCommand(text, history, nonInteractive)

	case "/showthink":
		switch arg {
		case "on":
			config.ShowThinking = true
			if !nonInteractive {
				saveConfig()
			}
			fmt.Fprintln(os.Stderr, "✅ Thinking text enabled.")
		case "off":
			config.ShowThinking = false
			if !nonInteractive {
				saveConfig()
			}
			fmt.Fprintln(os.Stderr, "✅ Thinking text disabled.")
		default:
			fmt.Fprintln(os.Stderr, "Usage: /showthink on|off")
		}

	case "/mcpfunc":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /mcpfunc <name> <auto|ask|deny|block> - If you set block you can set the next string which is a coma sep. tools name to block. If not set the current tool name will be block")
			return
		}
		if len(parts) < 3 {
			fmt.Fprintln(os.Stderr, "❌ Error: Missing permission level. Usage: /mcpfunc <name> <auto|ask|deny|block [tool1,tool2]>")
			return
		}

		toolName := parts[1]
		perm := strings.ToLower(parts[2])

		if perm != "auto" && perm != "ask" && perm != "deny" && perm != "block" {
			fmt.Fprintln(os.Stderr, "❌ Error: Invalid permission level. Use 'auto', 'ask', 'deny', 'block'.")
			return
		}
		switch perm {
		case "block":
			blockString := arg
			if len(parts) == 4 {
				blockString = parts[3]
			}
			config.BlockedTools = blockString
			// Guard the nil case: /mcpfunc x block before any /mcp connect
			// used to panic on the nil activeMCP receiver. The blocked list
			// is still stored and applied on the next connect.
			if activeMCP != nil {
				if err := activeMCP.refreshTools(); err != nil {
					fmt.Fprintf(os.Stderr, "⚠️  Blocked list set, but refresh failed: %v\n", err)
				}
			}
		default:
			config.MCPPermissions[toolName] = perm
		}
		if !nonInteractive {
			saveConfig()
		}
		fmt.Fprintf(os.Stderr, "✅ Permission for '%s' set to [%s]\n", toolName, perm)

	case "/mcp":
		if arg == "" {
			if activeMCP == nil {
				fmt.Fprintln(os.Stderr, "ℹ️  No MCP server connected.")
				fmt.Fprintln(os.Stderr, "Usage:")
				fmt.Fprintln(os.Stderr, "  /mcp tcp://<host>:<port>    — connect to a running MCP TCP server")
				fmt.Fprintln(os.Stderr, "  /mcp <cmd> [args...]        — launch and connect to an MCP stdio server")
				fmt.Fprintln(os.Stderr, "  /mcp off                    — disconnect current MCP server")
				fmt.Fprintln(os.Stderr, "  /mcp tools                  — list available tools")
				fmt.Fprintln(os.Stderr, "  /mcp docs list              — list available resources")
				fmt.Fprintln(os.Stderr, "  /mcp docs read <uri>        — read resource contents")
			} else {
				fmt.Fprintf(os.Stderr, "✅ MCP connected: %s\n", activeMCP.Spec)
				fmt.Fprintf(os.Stderr, "   %d tool(s) available\n", len(activeMCP.Tools()))
			}
			return
		}

		switch arg {
		case "docs":
			if activeMCP == nil {
				fmt.Fprintln(os.Stderr, "ℹ️  No MCP server connected.")
				return
			}
			args := strings.SplitN(strings.TrimSpace(text[len("/mcp docs"):]), " ", 2)
			if len(args) == 0 || args[0] == "" {
				fmt.Fprintln(os.Stderr, "Usage: /mcp docs <list|read [uri]>")
				return
			}
			ops := args[0]
			switch ops {
			case "list":
				resources, err := activeMCP.Resources()
				if err != nil {
					fmt.Fprintf(os.Stderr, "❌ resources/list: %v\n", err)
					return
				}
				if len(resources) == 0 {
					fmt.Fprintln(os.Stderr, "ℹ️  No resources available.")
					return
				}
				fmt.Fprintf(os.Stderr, "📄 Available resources (%d):\n", len(resources))
				for _, r := range resources {
					fmt.Fprintf(os.Stderr, "  • %s — %s\n", r.URI, r.Name)
					if r.Description != "" {
						fmt.Fprintf(os.Stderr, "    %s\n", r.Description)
					}
				}
				return

			case "read":
				if len(args) < 2 || strings.TrimSpace(args[1]) == "" {
					fmt.Fprintln(os.Stderr, "Usage: /mcp docs read <uri>")
					return
				}
				uri := args[1]
				content, err := activeMCP.ReadResource(uri)
				if err != nil {
					fmt.Fprintf(os.Stderr, "❌ resources/read %s: %v\n", uri, err)
					return
				}
				fmt.Fprintf(os.Stderr, "📄 Resource: %s\n%s\n", uri, content)
				return

			default:
				fmt.Fprintf(os.Stderr, "❌ Unknown docs op: %q. Use 'list' or 'read [uri]'.\n", ops)
				return
			}

		case "off", "disconnect":
			if activeMCP != nil {
				activeMCP.Close()
				activeMCP = nil
				fmt.Fprintln(os.Stderr, "🔌 MCP server disconnected.")
			} else {
				fmt.Fprintln(os.Stderr, "ℹ️  No MCP server connected.")
			}
			return

		case "tools":
			if activeMCP == nil {
				fmt.Fprintln(os.Stderr, "ℹ️  No MCP server connected.")
				return
			}
			tools := activeMCP.Tools()
			if len(tools) == 0 {
				fmt.Fprintln(os.Stderr, "ℹ️  No tools available.")
				return
			}
			fmt.Fprintf(os.Stderr, "🔧 Available MCP tools (%d):\n", len(tools))
			for _, t := range tools {
				fmt.Fprintf(os.Stderr, "  • %s — %s\n", t.Name, t.Description)
			}
			return

		case "schema":
			if activeMCP == nil {
				fmt.Fprintln(os.Stderr, "ℹ️  No MCP server connected.")
				return
			}
			tools := activeMCP.Tools()
			if len(tools) == 0 {
				fmt.Fprintln(os.Stderr, "ℹ️  No tools available.")
				return
			}
			fmt.Fprintf(os.Stderr, "🔧 MCP tool schemas:\n")
			for _, t := range tools {
				fmt.Fprintf(os.Stderr, "\n  [%s]\n  Description: %s\n  InputSchema:\n", t.Name, t.Description)
				var pretty interface{}
				if err := json.Unmarshal(t.InputSchema, &pretty); err == nil {
					b, _ := json.MarshalIndent(pretty, "    ", "  ")
					fmt.Fprintf(os.Stderr, "    %s\n", string(b))
				} else {
					fmt.Fprintf(os.Stderr, "    %s\n", string(t.InputSchema))
				}
			}
			return

		case "refresh":
			if activeMCP == nil {
				fmt.Fprintln(os.Stderr, "ℹ️  No MCP server connected.")
				return
			}
			if err := activeMCP.refreshTools(); err != nil {
				fmt.Fprintf(os.Stderr, "❌ Could not refresh tools: %v\n", err)
			} else {
				fmt.Fprintf(os.Stderr, "✅ Refreshed: %d tool(s)\n", len(activeMCP.Tools()))
			}
			return
		}

		// No sub-command matched — treat rest as MCP server spec to connect
		if activeMCP != nil {
			fmt.Fprintln(os.Stderr, "🔌 Disconnecting previous MCP server...")
			activeMCP.Close()
			activeMCP = nil
		}

		var newMCP *ResilientMCPClient
		var err error

		switch {
		case strings.HasPrefix(arg, "http"):
			raw, e := ConnectStreamableHTTP(arg)
			if e != nil {
				fmt.Fprintf(os.Stderr, "❌ MCP connect failed: %v\n", e)
				return
			}
			newMCP, err = NewResilientPassthrough(raw), e
		default:
			fmt.Fprintf(os.Stderr, "🚀 Launching MCP stdio server: %s\n", arg)
			newMCP, err = NewResilientStdio(parts[1:])
		}

		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ MCP connect failed: %v\n", err)
			return
		}

		activeMCP = newMCP
		tools := activeMCP.Tools()
		fmt.Fprintf(os.Stderr, "✅ MCP connected: %s\n", activeMCP.Spec)
		fmt.Fprintf(os.Stderr, "   %d tool(s) available:\n", len(tools))
		for _, t := range tools {
			fmt.Fprintf(os.Stderr, "   • %s — %s\n", t.Name, t.Description)
		}

	case "/s":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /s <index:filename>")
			return
		}
		idx_file := strings.Split(arg, ":")
		if len(idx_file) != 2 {
			fmt.Fprintf(os.Stderr, "error input must be idx:file-path")
			return
		}
		idxStr, filePath := idx_file[0], idx_file[1]
		expandedPath, err := expandHomeDir(filePath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "⚠️  Could not resolve path '%s': %v\n", filePath, err)
			return
		}
		idx, err := strconv.Atoi(idxStr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error, index must be integer")
			return
		}
		if !nonInteractive {
			if err := saveHistoryToFile(*history, idx, expandedPath); err != nil {
				fmt.Fprintf(os.Stderr, "❌ Failed to save: %v\n", err)
			} else {
				fmt.Fprintf(os.Stderr, "✅ Saved conversation up to index %d to: %s\n", idx, expandedPath)
			}
		}

	case "/cd":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /cd <directory>")
			return
		}
		if err := os.Chdir(arg); err != nil {
			fmt.Fprintf(os.Stderr, "[ERROR] can not chdir to %s - %v\n", arg, err)
		}
		fmt.Fprintln(os.Stderr, "Changed directory. You have to run restart mcp like /mcp mcp.exe")

	case "/new", "/n":
		// Print the stats of the period that just ended and start a fresh one.
		if snap := sessionStats.Snapshot(); snap.Tokens > 0 || snap.ToolCalls > 0 {
			printSessionStats(snap)
		}
		sessionStats.NewSessionPeriod()

		if len(*history) > 0 {
			firstUserMsg := ""
			for _, m := range *history {
				if m.Role == "user" {
					if s, ok := m.Content.(string); ok {
						firstUserMsg = s
						break
					}
					break
				}
			}
			if firstUserMsg == "" {
				firstUserMsg = "untitled"
			}

			oldName := generateContextName(firstUserMsg)
			if !nonInteractive {
				if err := saveHistory(); err != nil {
					fmt.Fprintf(os.Stderr, "⚠️  Could not save current session: %v\n", err)
				} else {
					fmt.Fprintf(os.Stderr, "✅ Saved current session to: %s\n", oldName)
				}
			}
		}

		*history = []Message{}
		// Fresh window: the offload one-shot no longer applies to it.
		ResetOffloadSession()
		pendingFileContent = nil

		if arg != "" {
			newName := generateContextName(arg)
			currentContextPath = filepath.Join(homeDir, ".aig", newName)
			fmt.Fprintf(os.Stderr, "✅ New context started with custom name: %s\n", newName)
		} else {
			currentContextPath = ""
			fmt.Fprintln(os.Stderr, "✅ New context started (name will be based on first question).")
		}

	case "/help":
		fmt.Fprintln(os.Stderr, "Commands:")
		fmt.Fprintln(os.Stderr, "  /new , /n                     - Clear conversation history (prints stats since last start, then resets)")
		fmt.Fprintln(os.Stderr, "  /stat                           - Print stats since the current start time")
		fmt.Fprintln(os.Stderr, "  /reset start                  - Print stats and reset the start time (keeps the session)")
		fmt.Fprintln(os.Stderr, "  /edit,                        - Open EDITOR to edit user message")
		fmt.Fprintln(os.Stderr, "  /edit <index>,                - Open EDITOR to edit user message using existing conversation index")
		fmt.Fprintln(os.Stderr, "  /s <hist_index:filename>      - Save the history index to a file")
		fmt.Fprintln(os.Stderr, "  /history or /h                - Show current chat history")
		fmt.Fprintln(os.Stderr, "  /list, /l                     - List all contexts")
		fmt.Fprintln(os.Stderr, "  /add <file>,/a                - Stage file for next message (user role)")
		fmt.Fprintln(os.Stderr, "  /addsystem <file>,/as         - Stage file for system message (system role)")
		fmt.Fprintln(os.Stderr, "  /r <cmd>                      - Run shell command and show output")
		fmt.Fprintln(os.Stderr, "  /m <model>                    - Switch model (e.g., /m gpt-4). To list models run /m list or /m ls")
		fmt.Fprintln(os.Stderr, "  /ms <model-summary>           - Switch model used for context summary to comress context")
		fmt.Fprintln(os.Stderr, "  /msurl <model-summary-URL>    - Switch the api endpoint for summary model. If empty the global one will be used")
		fmt.Fprintln(os.Stderr, "  /msto <number-in-secs>        - Set model summary timeout (e.g., 300 - which 300 secs)")
		fmt.Fprintln(os.Stderr, "  /url <url>                    - Switch API URL (http:// is prepended if protocol is missing)")
		fmt.Fprintln(os.Stderr, "  /apikey <key>               - Set the API key used for requests. Saved to .aigdotenv as OPENAI_API_KEY ('clear' to remove)")
		fmt.Fprintln(os.Stderr, "  /timeout or /t <dur>          - Set request timeout (e.g., 30s, 5m, 1h)")
		fmt.Fprintln(os.Stderr, "  /exit or /q                   - Exit REPL")
		fmt.Fprintln(os.Stderr, "  /use <name>                   - Switch to an existing context")
		fmt.Fprintln(os.Stderr, "  /save <name|path>             - Save the current context to a file")
		fmt.Fprintln(os.Stderr, "  /del <name>                   - Delete specific context")
		fmt.Fprintln(os.Stderr, "  /del all                      - Delete all contexts")
		fmt.Fprintln(os.Stderr, "  /debug <0|1|2>                - Enable/Disable debug and set debug level")
		fmt.Fprintln(os.Stderr, "  /show <thing>                 - Show details (e.g., /show context <name>)")
		fmt.Fprintln(os.Stderr, "  /showthink <on|off>           - Show thinking process. Default is off")
		fmt.Fprintln(os.Stderr, "  /cd <dirname>                 - Change to directory")
		fmt.Fprintln(os.Stderr, "  /mcp <spec>                   - Connect MCP server (tcp://host:port or cmd)")
		fmt.Fprintln(os.Stderr, "  /mcp off                      - Disconnect MCP server")
		fmt.Fprintln(os.Stderr, "  /mcp tools                    - List available MCP tools")
		fmt.Fprintln(os.Stderr, "  /mcp refresh                  - Refresh MCP tool list")
		fmt.Fprintln(os.Stderr, "  /mcpfunc <func> <perm>        - Set permission for tools func, auto|denied|ask")
		fmt.Fprintln(os.Stderr, "  /ctx set <N>|off              - Set context token limit (auto-trim when exceeded) or disable it")
		fmt.Fprintln(os.Stderr, "  /ctx pin|unpin [idx]          - Pin/unpin messages so pins survive auto compression")
		fmt.Fprintln(os.Stderr, "  /ctx search <go-regex>        - Search the current conversation and list matching messages")
		fmt.Fprintln(os.Stderr, "  /ctx view [idx]               - View one message in full")
		fmt.Fprintln(os.Stderr, "  /ctx delete <idx>             - Delete a message from the conversation")
		fmt.Fprintln(os.Stderr, "  /ctx edit [idx]               - Edit a message in $EDITOR and save it")
		fmt.Fprintln(os.Stderr, "  /ctx sum                      - Per-message context summary table")
		fmt.Fprintln(os.Stderr, "  /ctx idx note                 - idx is the normal conversation index (0 = first, like /h); negative counts from the end (-1 = last)")
		fmt.Fprintln(os.Stderr, "  /temp <float>                 - Set temperature for the model (0.0-1.0). 0 will use default from server. Saved to .aigdotenv")
		fmt.Fprintln(os.Stderr, "  /top-p <float>                - Set top-p for the model (0.0-1.0). 0 will use default from server. Saved to .aigdotenv")
		fmt.Fprintln(os.Stderr, "  /top-k <int>                  - Set top-k	for the model (0.0-1.0). 0 will use default from server. Saved to .aigdotenv")
		fmt.Fprintln(os.Stderr, "  /min-p <float>                - Set min-p for the model (0.0-1.0). 0 will use default from server. Saved to .aigdotenv")
		fmt.Fprintln(os.Stderr, "  /effort <level>                 - Thinking level sent as reasoning_effort: none, low, medium, high, xhigh or max (aliases: minimal->low, extra->xhigh). If the endpoint rejects xhigh/max, reset with 'default' which omits the field so the server uses its own default. Saved to .aigdotenv as REASONING_EFFORT")
		fmt.Fprintln(os.Stderr, "  /trimctx <idx|range>          - Remove messages at index or range (e.g. 3-5, -1--3)")
		fmt.Fprintln(os.Stderr, "  /autonudgedisabled <on|off>   - Disable the auto nudge feature")
		fmt.Fprintln(os.Stderr, "  /offload <on|off>             - Context offload: at the budget, ask the model to")
		fmt.Fprintln(os.Stderr, "                                  summarize in-place (no extra prefill), keep the")
		fmt.Fprintln(os.Stderr, "                                  summary in memory and restart the window under N/2 (half the /ctx budget).")
		fmt.Fprintln(os.Stderr, "  /configdir dir://<newdir>     - Switch config directory (.aigdotenv and .aig/). If run from from start add prefix dir:// so we dont treat the / as next command. eg. aig /n /configdir dir:///home/user/aig1 /repl - Within a session it is not required. ~ will be expanded into home dir")
		fmt.Fprintln(os.Stderr)
		fmt.Fprintf(os.Stderr, "Curl mode: using curl http://localhost:%d as base for these below cmds\n", statServerPort)
		fmt.Fprintln(os.Stderr, "  currently only reporting stats")
		fmt.Fprintln(os.Stderr, "Inline file attachment:")
		fmt.Fprintln(os.Stderr, "  Include file://<path> anywhere in your message to attach a file inline. <path> can also be a Go regexp pattern (e.g. file://*.go or file://aidocs/\\d+\\.md) which expands to the first 10 matching files.")
		fmt.Fprintln(os.Stderr, "  Example: Summarise this file:/home/user/notes.txt please")

	case "/save":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /save <context-file-name> Save the current context to a file. If it is a string then regard it as file name in the .aig directory.")
			return
		}
		fullArg := parts[1]
		expandedPath, err := expandHomeDir(fullArg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "⚠️  Could not resolve path '%s': %v\n", fullArg, err)
			return
		}
		if !strings.Contains(expandedPath, string(os.PathSeparator)) {
			expandedPath = filepath.Join(homeDir, ".aig", expandedPath)
		}
		if !nonInteractive {
			if err := saveHistoryToFile(*history, -1, expandedPath); err != nil {
				fmt.Fprintf(os.Stderr, "❌ Failed to save: %v\n", err)
				return
			}
			fmt.Fprintf(os.Stderr, "✅ Saved current context to: %s\n", fullArg)
		}
	case "/use":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /use <context-file-name/path> Load the context file name|path to current context. It will persist until you run /new. If it is a string then regard it as file name in the .aig directory. If it is a path then it will load the context from that path. If the file does not exist it will return an error")
			return
		}
		fullArg := parts[1]
		expandedPath, err := expandHomeDir(fullArg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "⚠️  Could not resolve path '%s': %v\n", fullArg, err)
			return
		}
		if !strings.Contains(expandedPath, string(os.PathSeparator)) {
			expandedPath = filepath.Join(homeDir, ".aig", expandedPath)
		}
		if _, err := os.Stat(expandedPath); os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "Error: context '%s' not found.\n", fullArg)
			return
		}
		if err := loadHistory(expandedPath, history); err != nil {
			fmt.Fprintf(os.Stderr, "Error loading context: %v\n", err)
			return
		}
		currentContextPath = expandedPath
		// A different window: the offload one-shot belongs to the previous one.
		ResetOffloadSession()
		fmt.Fprintf(os.Stderr, "✅ Switched to context: %s\n", fullArg)

	case "/list", "/l":
		fmt.Fprintln(os.Stderr, "📜 Contexts:")
		files, _ := os.ReadDir(filepath.Join(homeDir, ".aig"))
		found := false
		for _, f := range files {
			if !f.IsDir() {
				fmt.Fprintf(os.Stderr, "  - %s\n", f.Name())
				found = true
			}
		}
		if !found {
			fmt.Fprintln(os.Stderr, "  (No contexts found)")
		}
		fmt.Fprintf(os.Stderr, " Current context: %s\n", filepath.Base(currentContextPath))

	case "/del":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /del <name> or /del all")
			return
		}
		if arg == "all" {
			files, _ := os.ReadDir(filepath.Join(homeDir, ".aig"))
			count := 0
			for _, f := range files {
				if !f.IsDir() && strings.HasSuffix(f.Name(), ".json") {
					os.Remove(filepath.Join(homeDir, ".aig", f.Name()))
					count++
				}
			}
			fmt.Fprintf(os.Stderr, "🗑️ Deleted %d contexts.\n", count)
		} else {
			path := filepath.Join(filepath.Join(homeDir, ".aig"), arg+".json")
			if err := os.Remove(path); err != nil {
				fmt.Fprintf(os.Stderr, "Error deleting context: %v\n", err)
			} else {
				fmt.Fprintf(os.Stderr, "✅ Deleted context: %s\n", arg)
				if currentContextPath != "" && strings.Contains(currentContextPath, arg) {
					currentContextPath = ""
					*history = []Message{}
					ResetOffloadSession()
				}
			}
		}

	case "/debug":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /debug <0|1|2|on|off>")
			return
		}
		switch arg {
		case "0", "off":
			config.Debug = false
			config.DebugLevel = ""
		case "on":
			config.Debug = true
			config.DebugLevel = "1"
		default:
			config.Debug = true
			config.DebugLevel = strings.TrimSpace(arg)
		}
		if config.Debug && debugFile == nil && config.DebugLevel >= "2" {
			debugFile, _ = os.OpenFile("aig_stream_debug.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
		}
		if !nonInteractive {
			saveConfig()
		}
		if config.Debug {
			fmt.Fprintf(os.Stderr, "✅ Debug enabled (level: %s)\n", config.DebugLevel)
		} else {
			fmt.Fprintln(os.Stderr, "✅ Debug disabled")
		}

	case "/system", "/sys":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /system <text> It will create a new session. If text has file://<model-name> it will load the file <model-name>.system from the the current config directory. Normally at start the program already loaded for the corresponding model or when you switch model if these files are exist. This option allow you to load other model system to use for the current one")
			if len(*history) > 0 {
				fmt.Fprintf(os.Stderr, "Current %s prompt: '%s'\n", (*history)[0].Role, (*history)[0].Content)
			}
			return
		}
		var systemMsg *Message
		if strings.HasPrefix(arg, "file://") {
			systemMsg = loadSystemMsg(strings.TrimPrefix(arg, "file://"))
		} else {
			systemprompt := strings.Join(parts[1:], " ")
			systemMsg = &Message{Role: "system", Content: systemprompt}
		}
		os.WriteFile(filepath.Join(homeDir, config.Model+".system"), []byte(systemMsg.Content.(string)), 0o640)
		fmt.Fprintln(os.Stderr, "✅ System prompt added")
		*history = []Message{*systemMsg}
		ResetOffloadSession()

	case "/add", "/a":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /add <filename>")
			return
		}
		expandedPath, err := expandHomeDir(arg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "⚠️  Could not resolve path '%s': %v\n", arg, err)
			return
		}
		parts, err := processFile(expandedPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error processing file %s: %v\n", expandedPath, err)
			return
		}
		pendingFileContent = append(pendingFileContent, parts...)
		fmt.Fprintf(os.Stderr, "📎 Staged '%s' — will be included in your next message.\n", arg)
		fmt.Fprintf(os.Stderr, "   (Total staged parts: %d)\n", len(pendingFileContent))

	case "/addsystem", "/as":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /addsystem | /as <filename>. Add the file content to the system message")
			return
		}
		expandedPath, err := expandHomeDir(arg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "⚠️  Could not resolve path '%s': %v\n", arg, err)
			return
		}
		parts, err := processFile(expandedPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error processing file %s: %v\n", expandedPath, err)
			return
		}
		var content any
		if len(parts) == 1 && parts[0].Type == "text" {
			content = parts[0].Text
		} else {
			content = parts
		}
		*history = []Message{
			{Role: "system", Content: content},
		}
		ResetOffloadSession()

	case "/r":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /r <command>")
			return
		}
		runSystemCommand(strings.Join(parts[1:], " "))

	case "/m":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /m <model>")
			return
		}
		switch arg {
		case "list", "ls":
			url, _ := url.Parse(config.BaseURL)
			if o, err := u.Curl("GET", fmt.Sprintf("%s://%s/v1/models", url.Scheme, url.Host), "", "", []string{"Authorization: Bearer " + config.APIKey}, nil); err == nil {
				v := OpenAIModelsResponse{}
				if err1 := json.Unmarshal([]byte(o), &v); err1 == nil {
					fmt.Fprintf(os.Stderr, "%s\n", u.JsonDump(v, ""))
				} else {
					fmt.Fprintf(os.Stderr, "%s\n", err1.Error())
				}
			} else {
				fmt.Fprintf(os.Stderr, "Failed to query models list %s\n", err.Error())
			}
			return
		default:
			config.Model = arg
			fmt.Fprintf(os.Stderr, "Model switched to: %s\n", arg)
		}

	case "/ms":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /ms <summary-model>")
			return
		}
		config.SummaryModel = arg
		fmt.Fprintf(os.Stderr, "Summary Model switched to: %s\n", arg)

	case "/msto":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /msto <summary-model-timout> eg. 300s")
			return
		}
		config.SummaryModelTimeout = arg
		fmt.Fprintf(os.Stderr, "Summary Model Timeout switched to: %s\n", arg)
	case "/msurl":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /msurl <summary-model-url>. By default if empty it uses the same endpoint as global url")
			return
		}
		config.SummaryModelUrl = arg
		fmt.Fprintf(os.Stderr, "Summary Model URL switched to: %s\n", arg)

	case "/url":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /url <url> (http:// is added automatically if missing)")
			return
		}
		arg = ensureURLScheme(arg)
		url, err := url.Parse(arg)
		if err != nil || url.Scheme == "" || url.Host == "" {
			fmt.Fprintf(os.Stderr, "Invalid URL: %s\n", arg)
			return
		}
		firstPart := url.Scheme + "://" + url.Host
		if url.Path == "" {
			config.BaseURL = firstPart + "/v1/chat/completions"
		} else {
			config.BaseURL = firstPart + url.Path
		}
		fmt.Fprintf(os.Stderr, "URL switched to: %s\n", arg)

	case "/apikey", "/key":
		if arg == "" {
			cur := config.APIKey
			if cur == "" {
				cur = "(not set)"
			} else if len(cur) > 8 {
				cur = cur[:4] + "..." + cur[len(cur)-4:]
			}
			fmt.Fprintf(os.Stderr, "Usage: /apikey <key>. Use 'clear' to remove it. Current value: %s\n", cur)
			return
		}
		if arg == "clear" || arg == "off" || arg == "none" {
			config.APIKey = ""
			persistConfigParam("OPENAI_API_KEY", "", nonInteractive)
			fmt.Fprintln(os.Stderr, "✅ API key cleared")
			return
		}
		config.APIKey = arg
		persistConfigParam("OPENAI_API_KEY", arg, nonInteractive)
		fmt.Fprintln(os.Stderr, "✅ API key saved and will be used for API requests")

	// Sampling params are saved to .aigdotenv, so they persist across restarts.
	// 0 means "don't send the field, let the server use its default".
	case "/temp":
		if arg == "" {
			fmt.Fprintf(os.Stderr, "Usage: /temp <float> (e.g., 0.7). 0 means use server default. Current value: %v\n", config.Temperature)
			return
		}
		temp, err := strconv.ParseFloat(arg, 64)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Can not parse float: %s\n", err.Error())
			return
		}
		config.Temperature = temp
		persistConfigParam("TEMPERATURE", arg, nonInteractive)
		fmt.Fprintf(os.Stderr, "Temperature set to: %v\n", config.Temperature)
	case "/top-p":
		if arg == "" {
			fmt.Fprintf(os.Stderr, "Usage: /top-p <float> (e.g., 0.9). 0 means use server default. Current value: %v\n", config.TopP)
			return
		}
		topP, err := strconv.ParseFloat(arg, 64)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Can not parse float: %s\n", err.Error())
			return
		}
		config.TopP = topP
		persistConfigParam("TOP_P", arg, nonInteractive)
		fmt.Fprintf(os.Stderr, "Top-p set to: %v\n", config.TopP)
	case "/top-k":
		if arg == "" {
			fmt.Fprintf(os.Stderr, "Usage: /top-k <int> (e.g., 50). 0 means use server default. Current value: %v\n", config.TopK)
			return
		}
		topK, err := strconv.Atoi(arg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Can not parse int: %s\n", err.Error())
			return
		}
		config.TopK = topK
		persistConfigParam("TOP_K", arg, nonInteractive)
		fmt.Fprintf(os.Stderr, "Top-k set to: %d\n", config.TopK)
	case "/min-p":
		if arg == "" {
			fmt.Fprintf(os.Stderr, "Usage: /min-p <float> (e.g., 0.1). 0 means use server default. Current value: %v\n", config.MinP)
			return
		}
		minP, err := strconv.ParseFloat(arg, 64)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Can not parse float: %s\n", err.Error())
			return
		}
		config.MinP = minP
		persistConfigParam("MIN_P", arg, nonInteractive)
		fmt.Fprintf(os.Stderr, "Min-p set to: %v\n", config.MinP)
	case "/effort", "/reasoning":
		if arg == "" {
			cur := config.ReasoningEffort
			if cur == "" {
				cur = "server/model default"
			}
			fmt.Fprintf(os.Stderr, "Usage: /effort <none|low|medium|high|xhigh|max> ('default' to clear and use the server/model default if the endpoint rejects a level). Current value: %s\n", cur)
			return
		}
		level, ok := normalizeReasoningEffort(arg)
		if !ok {
			fmt.Fprintf(os.Stderr, "Unknown reasoning effort: %s (use none, low, medium, high, xhigh, max or default)\n", arg)
			return
		}
		config.ReasoningEffort = level
		persistConfigParam("REASONING_EFFORT", level, nonInteractive)
		shown := level
		if shown == "" {
			shown = "server/model default"
		}
		fmt.Fprintf(os.Stderr, "Reasoning effort set to: %s\n", shown)
	case "/timeout", "/t":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /timeout <duration> (e.g., 30s, 5m, 1h). Current value: ", config.Timeout)
			return
		}
		d, err := time.ParseDuration(arg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error parsing duration: %v\n", err)
			return
		}
		config.Timeout = d
		fmt.Fprintf(os.Stderr, "Timeout set to: %v\n", d)
		// end session values

	case "/p":
		fmt.Fprintf(os.Stderr, "Current config: %s\n", u.JsonDump(config, ""))
		if activeMCP != nil {
			fmt.Fprintf(os.Stderr, "MCP: %s (%d tools)\n", activeMCP.Spec, len(activeMCP.Tools()))
		} else {
			fmt.Fprintln(os.Stderr, "MCP: not connected")
		}

	case "/stat":
		printSessionStats(sessionStats.Snapshot())

	case "/reset":
		if arg != "start" {
			fmt.Fprintln(os.Stderr, "Usage: /reset start — print stats and restart the stats period (no new session)")
			return
		}
		if snap := sessionStats.Snapshot(); snap.Tokens > 0 || snap.ToolCalls > 0 {
			printSessionStats(snap)
		}
		sessionStats.NewSessionPeriod()
		fmt.Fprintln(os.Stderr, "✅ Stats period reset — a new start time has been recorded.")

	case "/show":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /show <thing> (e.g., /show context <name>)")
			return
		}
		if strings.HasPrefix(arg, "context ") {
			contextName := strings.TrimPrefix(arg, "context ")
			path := filepath.Join(homeDir, ".aig", contextName)
			if _, err := os.Stat(path); os.IsNotExist(err) {
				fmt.Fprintf(os.Stderr, "Error: context '%s' not found.\n", contextName)
				return
			}
			var tempHistory []Message
			if err := loadHistory(path, &tempHistory); err != nil {
				fmt.Fprintf(os.Stderr, "Error loading context: %v\n", err)
				return
			}
			fmt.Fprintf(os.Stderr, "📜 Showing context: %s\n", contextName)
			fmt.Fprintln(os.Stderr, strings.Repeat("-", 20))
			for _, msg := range tempHistory {
				switch msg.Role {
				case "user":
					fmt.Fprintf(os.Stderr, "user: %s\n", msg.Content)
				case "assistant":
					fmt.Fprintf(os.Stderr, "AI: %s\n", msg.Content)
				}
			}
			fmt.Fprintln(os.Stderr, strings.Repeat("-", 20))
		} else {
			fmt.Fprintf(os.Stderr, "Unknown thing to show: %s. Try '/show context <name>'\n", arg)
		}

	case "/configdir":
		arg = strings.TrimPrefix(arg, "dir://")
		if arg == "" {
			panic("Usage: /configdir dir://<newdir>. Understand ~ expansion into user home dir")
		}
		if currentContextPath != "" && !nonInteractive {
			saveHistory()
		}
		if !nonInteractive {
			saveConfig()
		}
		arg, _ = expandHomeDir(arg)
		absPath, err := filepath.Abs(arg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ Error resolving path: %v\n", err)
			return
		}
		homeDir = absPath
		_ = os.MkdirAll(homeDir, 0755)
		fmt.Fprintln(os.Stderr, "Re-load config")
		config = loadConfig()
		currentContextPath = getLatestContextPath()
		fmt.Fprintln(os.Stderr, u.JsonDump(config, ""))
		historyLoaded = false
		*history = []Message{}

		ResetOffloadSession()
		// Load the latest context from the new config directory, if one exists.
		// Without this, currentContextPath is set but the history stays empty,
		// so saveHistory() overwrites the previous context with an empty one.
		if currentContextPath != "" {
			if err := loadHistory(currentContextPath, history); err == nil {
				historyLoaded = true
				fmt.Fprintf(os.Stderr, "🔄 Resumed context: %s\n", filepath.Base(currentContextPath))
			} else {
				fmt.Fprintf(os.Stderr, "Warning: Could not load context: %v\n", err)
				currentContextPath = ""
			}
		}

		fmt.Fprintf(os.Stderr, "✅ Config directory switched to: %s\n", homeDir)
	case "/autonudgedisabled":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /autonudgedisabled <on|off>")
			return
		}
		switch arg {
		case "on":
			fmt.Fprintln(os.Stderr, "Disable autonudge")
			config.AutoNudgeDisabled = true
		default:
			fmt.Fprintln(os.Stderr, "Enable autonudge")
			config.AutoNudgeDisabled = false
		}
		if !nonInteractive {
			saveConfig()
		}

	case "/offload":
		if arg == "" {
			state := "off"
			if config.OffloadContext {
				state = "on"
			}
			fmt.Fprintf(os.Stderr, "Context offload is %s. Usage: /offload <on|off>\n", state)
			fmt.Fprintln(os.Stderr, "  on  — at the context budget, append a short summarize instruction to the")
			fmt.Fprintln(os.Stderr, "        LIVE context (keeps the llama.cpp prefix cache — no extra prefill),")
			fmt.Fprintln(os.Stderr, "        keep the summary in memory and restart the window (system head +")
			fmt.Fprintln(os.Stderr, "        summary + last turns, at most N/2 where N is the /ctx threshold). The normal in-band")
			fmt.Fprintln(os.Stderr, "        compress-middle path is not run while offload is on.")
			fmt.Fprintln(os.Stderr, "  off — use the default in-band context compression.")
			return
		}
		switch strings.ToLower(arg) {
		case "on":
			config.OffloadContext = true
			fmt.Fprintln(os.Stderr, "✅ Context offload ON — at the budget the context will be summarized to a file and the window restarted.")
		case "off":
			config.OffloadContext = false
			fmt.Fprintln(os.Stderr, "✅ Context offload OFF — using in-band compression.")
		default:
			fmt.Fprintf(os.Stderr, "Usage: /offload <on|off> (got %q)\n", arg)
			return
		}
		if !nonInteractive {
			saveConfig()
		}

	case "/unload":
		if arg == "" {
			fmt.Fprintln(os.Stderr, "Usage: /unload <model-name> - Unload a model from the backend")
			fmt.Fprintln(os.Stderr, "Example: /unload gpt-3.5-turbo")
			return
		}
		modelName := strings.TrimSpace(arg)
		if modelName == "" {
			fmt.Fprintln(os.Stderr, "❌ No model name provided.")
			return
		}
		url, _ := url.Parse(config.BaseURL)
		// Build the POST request body
		bodyBytes, _ := json.Marshal(map[string]string{"model": modelName})
		// Make the unload request
		if _, err := u.Curl("POST", fmt.Sprintf("%s://%s/v1/models/unload", url.Scheme, url.Host), string(bodyBytes), "application/json", []string{"Content-Type: application/json"}, nil); err == nil {
			fmt.Fprintf(os.Stderr, "✅ Model unloaded: %s\n", modelName)
		} else {
			fmt.Fprintf(os.Stderr, "❌ Failed to unload model %s: %v\n", modelName, err)
		}

	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n", cmd)
	}
}

// ---------------------------------------------------------------------------
// openInEditor — unchanged
// ---------------------------------------------------------------------------

func openInEditor(initialText string) (string, error) {
	editor := os.Getenv("EDITOR")
	if editor == "" {
		editor = os.Getenv("VISUAL")
	}
	if editor == "" {
		for _, candidate := range []string{"nano", "vi"} {
			if _, err := exec.LookPath(candidate); err == nil {
				editor = candidate
				break
			}
		}
	}
	if editor == "" {
		editor = "vi"
	}

	tmpFile, err := os.CreateTemp("", "aig-edit-*.txt")
	if err != nil {
		return "", fmt.Errorf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString(initialText); err != nil {
		return "", fmt.Errorf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	cmd := exec.Command("sh", "-c", fmt.Sprintf("%s %s", editor, tmpFile.Name()))
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("editor exited with error: %v", err)
	}

	content, err := os.ReadFile(tmpFile.Name())
	if err != nil {
		return "", fmt.Errorf("failed to read temp file: %v", err)
	}

	return string(content), nil
}

// ---------------------------------------------------------------------------
// runREPLFallback — plain bufio loop for non-TTY / piped input
// ---------------------------------------------------------------------------

func runREPLFallback(history *[]Message) {
	scanner := bufio.NewScanner(os.Stdin)
	for {
		fmt.Print("> ")
		if !scanner.Scan() {
			break
		}
		text := strings.TrimSpace(scanner.Text())
		if text == "" {
			continue
		}
		if text == "/exit" || text == "/q" {
			return
		}
		if text == "/h" {
			printHistory(*history)
			continue
		}
		if strings.HasPrefix(text, "/") {
			handleCommand(text, history, false)
			continue
		}

		cleanText, inlineContent := extractInlineFiles(text)
		userMsg := buildUserMessage(cleanText, inlineContent)

		if currentContextPath == "" {
			newContextName := generateContextName(cleanText)
			currentContextPath = filepath.Join(homeDir, ".aig", newContextName)
		}

		ctx := context.Background()
		baseLen := len(*history)
		*history = append(*history, Message{Role: "user", Content: userMsg})
		sessionStats.BeginInteraction()
		ans, thinking, l_history, err := askAI(ctx, *config, *history, false)
		sessionStats.EndInteraction()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			if turnProducedSomething(ans, thinking, ctx.Err() != nil) {
				commitInterruptedTurn(history, l_history, ans, thinking, true)
			} else {
				rollbackFailedTurn(history, l_history, baseLen)
			}
			continue
		}
		*history = append(l_history, Message{
			Role:     "assistant",
			Content:  ans,
			Thinking: thinking,
		})
		// Same rule as the shell REPL: decide on the window askAI actually
		// sent, so an offload rebuild inside askAI is not compressed twice.
		if shouldTrim(*config, contextSize(l_history), false) {
			fmt.Fprintf(os.Stderr, "📊 History ~%d tokens over budget %d — compressing…\n",
				contextSize(l_history), trimBudget(*config))
			*history = trimContext(ctx, *config, l_history)
		} else {
			*history = l_history
		}
	}
}
