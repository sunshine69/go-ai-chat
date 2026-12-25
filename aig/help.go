package main

import (
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"time"
)

// printHelp is the entry point for "-h". It prints the short help by default
// and the full help (every flag, every REPL command with details, plus a
// worked example) for "-h all". For "-h mcp" it connects to the MCP source
// given with "-mcp <spec>" (or AIG_MCP in the environment) and lists its
// tools. With no MCP source supplied "-h mcp" is an error.
func printHelp(kind string) {
	switch kind {
	case "", "short", "quick":
		printShortHelp()
	case "all", "full", "commands":
		printFullHelp()
	case "mcp":
		printMCPHelp()
	default:
		fmt.Fprintf(os.Stderr, "❌ Unknown help topic '%s'. Try: -h, -h all, or -h mcp\n", kind)
	}
}

func printShortHelp() {
	fmt.Println(`aig — AI assistant CLI

Usage:
  aig                          start a session (resumes the last context)
  aig -h                       this help
  aig -h all                   full help: every flag, every REPL command
  aig -h mcp -mcp <spec>       connect to an MCP server and list its tools
  aig version                  print version and build info

════════════════════════════════════════════════════════════════════════════
EXAMPLE — how it is typically launched
════════════════════════════════════════════════════════════════════════════

  aig -jwt-secret XXXX /mcp http://localhost:8081/mcp/<mcp-sub-dir> /configdir . /repl

  aig                          start aig
  -jwt-secret XXXX             shared secret used to authenticate MCP
                               connections (read at startup, before anything
                               else happens)
  /mcp http://localhost:8081/mcp/<mcp-sub-dir>
                               connect to a streamable-HTTP MCP server at that
                               URL before chatting, so its tools are available
                               to the model
  /configdir .                 use the CURRENT directory as the config
                               directory: .aigdotenv (env settings like
                               BASE_URL, model, temperature, REASONING_EFFORT)
                               and .aig/ (saved contexts) live here instead of
                               your home directory
  /repl                        start the interactive REPL session

  Arguments starting with / are processed in order before the conversation
  starts — this one-liner connects MCP, switches config directory, then drops
  you into the REPL.

One-shot mode (no REPL):
  aig /ask "your question"     ask once and exit (/c, /chat, /question are aliases)
  aig /mcp <spec> /ask "..."   one-shot question with MCP tools attached

Tip: "aig -h all" lists every REPL command in detail.`)
}

func printFullHelp() {
	printShortHelp()
	fmt.Println(`
════════════════════════════════════════════════════════════════════════════
  Note: when "-h" is given, aig does NOT start a session — it prints help
  and exits. To run the example command line above interactively, just drop
  the "-h".
════════════════════════════════════════════════════════════════════════════
CLI FLAGS (parsed at startup)
════════════════════════════════════════════════════════════════════════════
  version                      print version and build info, then exit
  -h | -help | --help          print help; optional topic may follow:
                                 -h        this short help
                                 -h all    this full help (all commands)
                                 -h mcp    connect to MCP and list tools
  -jwt-secret <secret>         shared secret for authenticating MCP
                               connections (also honored inside REPL:
                               /jwt-secret <secret>)
  -allowed-tools <patterns>    comma-separated regexes; only MCP tools whose
                               name matches are offered to the model
                               (overrides config allowlist)
  -mcp <spec>                  MCP server spec (used by "-h mcp"; same formats
                               as the /mcp command)
  AIG_MCP=<spec>               environment alternative to -mcp
  STAT_SERVER_PORT=<port>      port of the built-in stats/curl server

════════════════════════════════════════════════════════════════════════════
REPL COMMANDS — every command, in detail
════════════════════════════════════════════════════════════════════════════
Conversation control:
  <question>                   ask the model; include file://<path> anywhere
                               in the message to attach that file inline
  /help                        show this command list inside a session
  /edit                        open $EDITOR to edit the user message
  /edit <index>                open $EDITOR to edit an existing user message
                               by conversation index
  /new , /n                    clear conversation history (prints stats since
                               last start, then resets); /n is an alias
  /history or /h               show the current chat history
  /r <cmd>                     run a shell command and show its output
  /cd <dirname>                change the current working directory

Context management:
  /save <name|path>            save the current context; a bare name is stored
                               in the .aig config directory, a path is used
                               verbatim (~ is expanded)
  /use <name|path>             load a saved context (name in .aig dir, or
                               path). Persists until /new
  /list , /l                   list all saved contexts
  /del <name>                  delete a specific context
  /del all                     delete ALL contexts
  /show context <name>         show details of a saved context
  /stat                        print stats since the current start time
  /reset start                 print stats and reset the start time (keeps the
                               session)
  /ctx                         show the context limit and current usage
  /ctx set <N>|off             set context token limit (auto-trim when
                               exceeded; min 500) or disable the limit
  /trimctx <idx|range|auto|force>
                               remove messages at index or range
                               (e.g. 3-5, -1--3); "auto" uses the current
                               compression; "force" trims deterministically
                               to <=maxctx/2 with no AI summarize

Model selection and tuning:
  /m <model>                   switch model (e.g. /m gpt-4). List models with
                               /m list or /m ls
  /ms <model-summary>          switch the model used to summarize (compress)
                               context
  /msurl <URL>                 switch the API endpoint for the summary model;
                               empty reverts to the global one
  /msto <seconds>              set model-summary timeout (e.g. 300)
  /url <url>                   switch the API URL (http:// is prepended if the
                               protocol is missing)
  /unload <model>              unload a model from the backend
  /temp <float>                set temperature (0.0-1.0); 0 uses the server
                               default. Saved to .aigdotenv
  /top-p <float>               set top-p (0.0-1.0); 0 uses the server default.
                               Saved to .aigdotenv
  /top-k <int>                 set top-k; 0 uses the server default. Saved to
                               .aigdotenv
  /min-p <float>               set min-p (0.0-1.0); 0 uses the server default.
                               Saved to .aigdotenv
  /effort , /reasoning <level> thinking level sent as reasoning_effort:
                               none, low, medium, high (aliases minimal/xhigh/
                               max fold to the nearest). 'default' omits the
                               field so the model uses its own default. Saved
                               to .aigdotenv as REASONING_EFFORT
  /timeout | /t <dur>          set request timeout (e.g. 30s, 5m, 1h)
  /p                           dump the current config (JSON) and MCP status

Messages and system prompt:
  /add <file> , /a             stage a file for the next message (user role)
  /addsystem <file> , /as      stage a file for the system message (system
                               role)
  /system , /sys <text>        create a new session; if the text is
                               file://<name> it loads <name>.system from the
                               config directory
  /showthink <on|off>          show/hide the model's thinking process
                               (default off)

MCP (Model Context Protocol):
  /mcp <spec>                  connect to an MCP server. Formats:
                                 tcp://host:port          TCP server
                                 http(s)://host:port/path streamable-HTTP
                                 server (a bare path also works on localhost)
                                 cmd [args...]            launch a stdio server
  /mcp off                     disconnect the current MCP server
  /mcp tools                   list available MCP tools
  /mcp refresh                 refresh the MCP tool list
  /mcp docs list               list MCP resources
  /mcp docs read <uri>         read a resource's contents
  /mcpfunc <func> <perm>       set tool permission: auto|ask|deny; with
                               "block" also blocks the next comma-separated
                               tool names (default: this tool)
  /s <hist_index:filename>     save the history up to index to a file

One-shot / non-interactive mode (anything instead of /repl as the last arg):
  aig /ask <question>          ask once and exit; aliases: /c, /chat,
                               /question. Thinking output and auto-nudge are
                               disabled automatically. The run MUST end with an
                               ask command — earlier arguments are setup.
  aig /m qwen4 /url <url> /ask "..."
                               set model/endpoint, then ask — all slash commands
                               work exactly as in the REPL
  aig /mcp <spec> /ask "..."   connect MCP first, then ask with tools available
  aig /n /ask "..."            start a fresh session, then ask
  aig "plain question text"    NOT supported — arguments must start with /
  aig /new /repl               start the REPL after a fresh context
  Note: a one-shot run is EPHEMERAL by default — no .aigdotenv and no context
  file are written, so /save, /use and /s are no-ops. Add /configdir <dir> to
  make it persistent: the settings and the context file are saved to that dir,
  and re-running with the same /configdir resumes the previous session (use /n
  to start a new one instead).

Session, config and diagnostics:
  /configdir dir://<newdir>    switch the config directory (.aigdotenv and
                               .aig/). Use the dir:// prefix so the leading /
                               is not treated as the next command, e.g.:
                                 aig /n /configdir dir:///home/user/aig1 /repl
                               Inside a session the prefix is not required;
                               ~ expands to the home directory. On the command
                               line a one-shot run with /configdir persists its
                               settings and context to that dir and resumes them
                               on the next run with the same /configdir.
  /jwt-secret <secret>         set the MCP auth secret inside a session
  /autonudgedisabled <on|off>  disable/enable the auto-nudge feature
  /offload <on|off>            context offload mode: at the budget, summarize
                               the conversation in memory and restart the
                               window (system head + summary + last turns)
  /debug <0|1|2|on|off>        enable/disable debug and set the debug level
  /exit , /q                   exit the REPL (Ctrl+D also works)
  Ctrl+C                       cancels the in-flight request; does NOT quit`)

	fmt.Println()
	fmt.Println("Stats HTTP endpoints (curl mode):")
	fmt.Printf("  curl http://localhost:%d/...  (stats reporting)\n", statServerPort)
}

// printMCPHelp implements "-h mcp": connect to the MCP source and list tools.
func printMCPHelp() {
	spec := mcpSpecFromArgs()
	if spec == "" {
		fmt.Fprintln(os.Stderr, "❌ -h mcp needs an MCP source. Accepted forms:")
		fmt.Fprintln(os.Stderr, "   aig -h mcp /mcp <url-or-command>      (REPL-style, e.g. /mcp http://host:8081/mcp/tmp)")
		fmt.Fprintln(os.Stderr, "   aig -h mcp -mcp <url-or-command>      (flag style)")
		fmt.Fprintln(os.Stderr, "   AIG_MCP=<url-or-command>               (environment)")
		fmt.Fprintln(os.Stderr, `   <spec> is an http(s):// URL, a tcp://host:port, or a command to launch via stdio`)
		fmt.Fprintln(os.Stderr, "   Example: aig -h mcp /mcp \"npx -y @modelcontextprotocol/server-filesystem /tmp\"")
		fmt.Fprintln(os.Stderr, "   See -h for all CLI flags and REPL commands.")
		os.Exit(2)
	}

	var client *ResilientMCPClient
	var err error

	switch {
	case strings.HasPrefix(spec, "http"):
		raw, e := ConnectStreamableHTTP(spec)
		if e != nil {
			fmt.Fprintf(os.Stderr, "❌ MCP connect failed: %v\n", e)
			if !hadJWTFlag && strings.Contains(e.Error(), "401") {
				fmt.Fprintln(os.Stderr, "   The server requires authentication. Pass the secret with:  -jwt-secret <secret>")
			}
			os.Exit(1)
		}
		client, err = NewResilientPassthrough(raw), e
	case strings.HasPrefix(spec, "tcp://"):
		hostPort := strings.TrimPrefix(spec, "tcp://")
		conn, e := net.DialTimeout("tcp", hostPort, 10*time.Second)
		if e != nil {
			fmt.Fprintf(os.Stderr, "❌ MCP connect failed (tcp %s): %v\n", hostPort, e)
			os.Exit(1)
		}
		client = NewResilientPassthrough(&MCPClient{
			conn:             conn,
			spec:             spec,
			isStreamableHTTP: false,
		})
	default:
		parts := strings.Fields(spec)
		fmt.Fprintf(os.Stderr, "🚀 Launching MCP stdio server: %s\n", spec)
		client, err = NewResilientStdio(parts)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ MCP connect failed: %v\n", err)
		os.Exit(1)
	}
	defer client.Close()

	fmt.Fprintf(os.Stderr, "✅ MCP connected: %s\n", spec)

	// Resources, if the server exposes any.
	if resources, e := client.Resources(); e == nil && len(resources) > 0 {
		fmt.Fprintf(os.Stderr, "📚 MCP resources (%d):\n", len(resources))
		for _, r := range resources {
			name := r.Name
			if name == "" {
				name = r.URI
			}
			desc := r.Description
			if desc != "" {
				desc = " — " + desc
			}
			fmt.Printf("   • %s  (%s)%s\n", name, r.URI, desc)
		}
	}

	tools := client.Tools()
	fmt.Fprintf(os.Stderr, "🔧 MCP functions (%d):\n", len(tools))
	names := make([]string, 0, len(tools))
	byName := map[string]string{}
	for _, t := range tools {
		names = append(names, t.Name)
		byName[t.Name] = t.Description
	}
	sort.Strings(names)
	for _, n := range names {
		desc := byName[n]
		if desc == "" {
			desc = "(no description)"
		}
		fmt.Printf("   • %s — %s\n", n, desc)
	}
}

// mcpSpecFromArgs returns the MCP spec for "-h mcp": first from the REPL-style
// "/mcp <spec>" pair, else the -mcp flag, else the AIG_MCP environment variable.
func mcpSpecFromArgs() string {
	if s := takeCommand("mcp"); s != "" {
		return s
	}
	if s := takeFlag("mcp"); s != "" {
		return s
	}
	if s := os.Getenv("AIG_MCP"); s != "" {
		return s
	}
	return ""
}
