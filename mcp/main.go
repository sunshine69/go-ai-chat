package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strings"

	"github.com/mark3labs/mcp-go/server"
	u "github.com/sunshine69/golang-tools/utils"
)

var (
	version   string // Will hold the version number
	buildTime string // Will hold the build time
)

func printVersionBuildInfo() {
	fmt.Printf("Version: %s\nBuild time: %s\n", version, buildTime)
}

// CLI flag parsing
type config struct {
	transport string // "stdio" | "sse" | "streamable"
	host      string
	port      int
	basePath  string
	workDir   string
	toolSet   string // extra tools to load, comma sep
	proxy     string // proxy host:port
	// netAllowAll is the CLI spelling of ALLOWED_URL_OPEN=1: the network firewall
	// keeps auditing every target but blocks nothing (report-only).
	netAllowAll bool
}

var (
	defaultAllowCmd  string
	defaultAllowPath string
	ForbiddenString  = []string{`~/.`, `$HOME`, `${HOME}`, `sudo`, `find /`} // trailing spaces removed so bare tokens like ~/.ssh / sudo match
	pathErrorMsg     string
	PathPtn          *regexp.Regexp
	execCmdPtnString string
	// hardBlockArg0: base program names that are NEVER permitted as the executable
	// via exec_command, even if allowlisted. These reintroduce a shell or cross a
	// privilege/execution boundary, defeating the no-shell guarantee.
	hardBlockArg0 = map[string]bool{
		"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true,
		"fish": true, "csh": true, "tcsh": true,
		"cmd": true, "cmd.exe": true, "powershell": true, "pwsh": true, "wsl": true,
		"env": true, "xargs": true, "nohup": true, "setsid": true, "run": true,
		"sudo": true, "su": true, "doas": true, "pkexec": true,
	}
	unixFileTools       = []string{"cat", "find", "head", "ls", "cp", "mv", "rm", "chmod", "chown", "touch", "file", "stat", "ln", "realpath", "dirname", "basename", "cd"}
	gmailCredentialFile string // json file taken from google developer console
)

func init() {
	regexp.MustCompile(execCmdPtnString)
	// The allow patterns act as a whitelist — anything not matching is denied,
	// so a block pattern on top would be redundant. Block patterns are left empty
	// by default; users can set BLOCKED_TERM_CMD_PTN / BLOCKED_PATH_PTN themselves
	// if they want a denylist-only approach (i.e. no allow pattern set).
	//
	// NOTE: bare shells (bash/sh/cmd/powershell) are intentionally omitted.
	// Allowing them lets an agent run anything via `bash -c "..."`, bypassing
	// this check entirely. The MCP server's own file/search tools cover most
	// use cases that would otherwise need shell piping. Add them deliberately
	// if you accept that trade-off.

	// ---------------------------------------------------------------------------
	// Shared — identical on every platform. Each group is a string fragment that
	// gets concatenated into the final regex alternation.
	// ---------------------------------------------------------------------------
	sharedCmds := `` +
		// --- Go toolchain gorun is mine ---
		`go|gobind|gofmt|gomobile|govet|gorun|` +
		// --- Rust ---
		`cargo|rustc|rustfmt|rustup|` +
		// --- Java / JVM ---
		`java|javac|javadoc|jar|mvn|mvnw|gradle|gradlew|ant|kotlin|kotlinc|scala|scalac|sbt|keytool|` +
		// --- .NET (cross-platform subset) ---
		`dotnet|mono|paket|fsi|` +
		// --- Python ---
		`python3|pip3|uv|pipenv|poetry|pytest|pylint|flake8|` +
		// --- Node / JS / TS ---
		`node|npm|npx|yarn|pnpm|bun|ng|tsc|eslint|webpack|vite|esbuild|` +
		// --- Ruby ---
		// `ruby|gem|bundle|rake|rspec|rubocop|` +
		// --- PHP ---
		`php|composer|phpunit|phpcs|phpstan|` +
		// --- Mobile ---
		`adb|fastboot|flutter|dart|` +
		// --- Version control ---
		`git|gh|gitlab|git-lfs|pre-commit|` +
		// --- Containers ---
		// `docker|podman|` +
		// --- Kubernetes ---
		`kubectl|helm|kustomize|skaffold|argocd|flux|linkerd|` +
		`kind|minikube|kubens|k9s|` +
		// --- IaC ---
		`terraform|terragrunt|tofu|pulumi|packer|ansible|ansible-playbook|ansible-vault|ansible-galaxy|vagrant|` +
		// --- AWS ---
		`aws|aws-vault|sam|cdk|amplify|copilot|eksctl|` +
		// --- GCP ---
		// `gcloud|gsutil|bq|firebase|` +
		// --- Azure ---
		`az|azd|azcopy|func|bicep|` +
		// --- HashiCorp (non-terraform) ---
		`vault|consul|` +
		// --- Serverless / modern platforms ---
		// `serverless|sls|fly|vercel|netlify|wrangler|supabase|` +
		// --- Database CLIs ---
		`psql|mysql|sqlite3|mongosh|redis-cli|` +
		// --- Secrets / security ---
		// `sops|op|chamber|age|` +
		// --- Misc dev tools ---
		`jq|yq|perl|lua|`

	// ---------------------------------------------------------------------------
	// Platform-specific additions — things that only exist (or only make sense)
	// on that OS, then combined with sharedCmds into the final pattern.
	// ---------------------------------------------------------------------------
	switch runtime.GOOS {
	case "windows":
		windowsCmds :=
			// --- C / C++ (MSVC + MinGW) ---
			`gcc|g\+\+|clang|clang\+\+|cl|link|make|cmake|ninja|msbuild|nmake|` +
				// --- .NET (Windows-only tools) ---
				`nuget|msbuild|vstest\.console|signtool|csc|vbc|` +
				// --- Windows shell builtins ---
				`where|type|dir|echo|set|copy|move|del|mkdir|rmdir|xcopy|robocopy|attrib|icacls|` +
				// --- WSL ---
				`wsl|`
			// We allow the space after, could be none which has a limitation, eg. if command 'cd' is not in the list but there is command cdk, then 'cd path' will be accepted. To solve it we might be throughly review each cmd and which one allow space which one not.
		defaultAllowCmd = `^(` + sharedCmds + windowsCmds + `)[\s]*.*$`

		// — regexp.MustCompile on that pattern panics at startup. This rewrite
		// gets the same "no .. anywhere" guarantee via segment-level alternation,
		// same technique as the unix pattern.
		//
		// Allows: relative paths (backslash or forward slash separators, one
		// "..\" step up), OR absolute paths under the literal env-var tokens
		// %TEMP%, %TMP%, %USERPROFILE% (agent should pass these unresolved —
		// the OS/shell expands them, we never see or need to know the real path).
		//
		// Deliberately does NOT allow bare drive-letter paths (C:\Users\...) or
		// UNC paths (\\server\share) — colon and leading backslash are excluded
		// from every segment, so both classes fail to match. If you want direct
		// drive-letter access, that's a real widening of the blast radius (any
		// path on that drive vs. a scoped temp/profile dir) and should be an
		// explicit, deliberate addition — same trade-off logic as the bare-shell
		// omission above.
		// `\.{3,}` carries the Go package wildcard (`.\...`, `..\...`) through the
		// Windows pattern too; a bare ".." step remains unmatched.
		winSegment := `(?:[^./\\:*?"<>|][^\\/:*?"<>|]*|\.[^./\\:*?"<>|][^\\/:*?"<>|]*|\.{3,}|\.)`
		sep := `[\\/]`
		winSegments := winSegment + `(?:` + sep + winSegment + `)*`
		winPathBody := winSegments + sep + `?`
		winRelative := `(?:(?:\.\.` + sep + `|\.` + sep + `)(?:` + winPathBody + `)?|` + winPathBody + `)`
		winAbs := `(?:%TEMP%|%TMP%|%USERPROFILE%)(?:` + sep + `(?:` + winPathBody + `)?)?`
		defaultAllowPath = `(?i)^(?:` + winRelative + `|` + winAbs + `)$`

		pathErrorMsg = `[ERROR] denied access for path: '%s'. ONLY RELATIVE PATH TO THE CURRENT DIR AND ONE LEVEL UPPER ARE ALLOWED. EXCEPTIONS ARE ABSOLUTE PATH START FROM TEMP DIR`
		PathPtn = regexp.MustCompile(`(?:[a-zA-Z]:\\|\\\\|\.\\|\.\.\\)[a-zA-Z0-9_\.\-\\]+`)

	default: // linux, darwin, and everything else
		unixCmds :=
			// --- C / C++ ---
			`gcc|g\+\+|clang|clang\+\+|make|cmake|ninja|m4|bison|flex|` +
				// --- Archive / transfer ---
				`tar|zip|unzip|7z|curl|wget|zstd|` +
				// --- macOS ---
				`xcodebuild|xcrun|brew|open|pbcopy|` +
				// --- File / text utils ---
				strings.Join(unixFileTools, "|") + "|sed|awk|cut|tr|du|df|grep|tail|wc|diff|patch|sort|uniq|xargs|" +
				// --- Network ---
				`ssh|scp|rsync|nc|` +
				// --- Archive / compression (unix-only formats) ---
				`gzip|gunzip|bzip2|xz|zstd|lzma|` +
				// --- Linux package managers ---
				// `apt|apt-get|apt-cache|yum|dnf|apk|pacman|snap|` +
				// --- Unix misc ---
				`nohup|echo|env|which|date|pwd|uname|tput|xdg-open|xclip|openssl|` +
				// --- gradlew wrapper (unix executable) ---
				`\.\/gradlew|`

		defaultAllowCmd = `^(` + sharedCmds + unixCmds + `)[\s]*.*$`

		// Relative-to-cwd (one "../" allowed), OR absolute under /tmp or /var/tmp.
		// Every path segment must not be exactly ".." — this closes traversal
		// both in the relative form (../../etc/passwd) and inside the /tmp
		// exception (/tmp/../etc/shadow). See detailed segment-matching notes
		// in the earlier version of this comment.
		// A segment is: a normal name, a dotfile, exactly ".", or THREE-PLUS dots.
		// The last alternative is what makes Go package wildcards (`go test ./...`,
		// `go get -u ./...`, `../...`) pass: RE2 alternation tries it only for
		// runs of 3+ dots, so a bare ".." step is still unmatched and `../../x`
		// stays denied. Do NOT add a plain `\.\.` alternative here — that re-opens
		// directory traversal.
		pathSegment := `(?:[^./:\s][^/\s]*|\.[^./\s][^/\s]*|\.{3,}|\.)`
		segments := pathSegment + `(?:/` + pathSegment + `)*`
		pathBody := segments + `/?` // fix: allow one optional trailing slash after the last segment
		relativePath := `(?:(?:\.\./|\./)(?:` + pathBody + `)?|` + pathBody + `)`
		tmpPath := `(?:/tmp|/var/tmp)(?:/(?:` + pathBody + `)?)?`
		defaultAllowPath = `^(?:` + relativePath + `|` + tmpPath + `)$`

		pathErrorMsg = `[ERROR] denied access for path: '%s'. ONLY RELATIVE PATH TO THE CURRENT DIR AND ONE LEVEL UPPER ARE ALLOWED. EXCEPTIONS ARE /tmp and /var/tmp. That is ./XXX ../XXX XXX /tmp, /var/tmp should work, BUT NOT / and ../../`
		PathPtn = regexp.MustCompile(`(?:^|\s)([\.\/][a-zA-Z0-9_\.\-\/]*)`)
	}
	execCmdPtnString = u.Getenv("EXEC_CMD_PTN", `(?i)^`+
		// `go <anything>` for the whole Go toolchain: any subcommand (build, test,
		// get, mod tidy, mod clean, workspace, pkg, vendor, doc, bench, ...)
		// plus any flags/targets. `[^;|&<>]` keeps shell chaining out of the
		// match; path-shaped tokens (`./...`, `a/b/c...`, `pkg/config@*`) are
		// then audited by checkPath, which accepts Go package wildcards.
		`(?:go(?: +[^\s;|&<>]+(?: +[^;|&<>]*)*)?|`+
		`npm(?: +(?:version|install|run)(?: +[^;|&<>]*)*)?|`+
		`terraform(?: +(?:version|init|plan|apply|destroy)(?: +[^;|&<>]*)*)?|`+
		`rustc(?: +-[^ ]+(?: +[^;|&<>"']*)*)?|`+
		`cargo(?: +(?:version|build|fmt|check|clean|doc|new|init|add|remove|test|bench|update|search|install|uninstall|help|clippy)(?: +[^;|&<>"']*)*)?|`+
		`git(?: +(?:[^;|&<>]|'[^']*')+)?|`+
		// `python3(?: +[^;|&<>"']*)*|` +
		// `node(?: +[^;|&<>"']*)*|` +
		// `php(?: +[^;|&<>"']*)*|` +
		// `ruby(?: +[^;|&<>"']*)*|` +
		// `perl(?: +[^;|&<>"']*)*|` +
		// `make(?: +[^;|&<>"']*)*|`+
		// `cmake(?: +[^;|&<>"']*)*|`+
		// `ninja(?: +[^;|&<>"']*)*|` +
		`jq(?: +[^;|&<>]*)*|`+
		`yq(?: +[^;|&<>]*)*|`+
		`grep(?: +[^;|&<>]*)*|`+
		`curl(?: +[^;|&<>]*)*|`+
		`wget(?: +[^;|&<>]*)*)$`)
}

func parseArgs() config {
	cfg := config{
		transport: "stdio",
		host:      "0.0.0.0",
		port:      8080,
		basePath:  "",
	}

	flag.StringVar(&cfg.transport, "t", cfg.transport, `Transport: "stdio" (default), "sse", or "streamable"`)
	flag.StringVar(&cfg.host, "H", cfg.host, "Host to listen on")
	flag.IntVar(&cfg.port, "p", cfg.port, "Port to listen on")
	flag.StringVar(&cfg.basePath, "base-path", cfg.basePath, "URL base path prefix")
	flag.StringVar(&cfg.workDir, "work-dir", ".", "Working dir")
	flag.StringVar(&cfg.toolSet, "tools", "", "Extra tools to load in addition to base tools. Comma-separated. Possible values: postgres, octo, browser, godoc, all")
	flag.StringVar(&cfg.proxy, "proxy", "", "HTTP proxy server host:port (e.g. localhost:8080). When set, exports HTTP_PROXY/HTTPS_PROXY env vars and uses proxy for all network tools.")
	flag.BoolVar(&cfg.netAllowAll, "net-allow-all", false, "Disable the network allowlist: every network target is allowed, and only logged to stderr as '|NET|would-deny|' (report-only). Equivalent to env ALLOWED_URL_OPEN=1, but explicit on the command line. The always-deny belt (cloud metadata endpoints, non-http(s) schemes, single-label hosts) still applies.")
	flag.StringVar(&jwtSecret, "jwt-secret", "", `Shared HMAC secret (HS256), must match the chat client's -jwt-secret. When set, the streamable transport requires every request to carry Authorization: Bearer <jwt>, and the token's 'sub' claim becomes the model name in the network audit log. Stdio transport is never authenticated.`)
	flag.StringVar(&gmailCredentialFile, "gmail-app-cred", "", `Gmail oauth2 credentials file. Create an OAuth client in Google Cloud Console, type "Desktop app," download the JSON → save as your credentialsPath. Then enable the Gmail API for that project. On the first run, do the browser-consent`)

	flag.Usage = printUsage
	flag.Parse()
	return cfg
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `Usage: mcp-server [options]

Examples:
  # stdio (default — Claude Desktop / local MCP clients)
  mcp-server

  # Streamable HTTP transport (newer MCP clients, llama-server web UI)
  mcp-server -t streamable -p 8081
    POST /mcp   — single endpoint for all JSON-RPC

Environment variables (all accept Go regex patterns):
  ALLOWED_TERM_CMD_PTN   Whitelist for run_terminal_command. Anything not matching
                         is denied. Default (%s):
                         %s

  BLOCKED_TERM_CMD_PTN   Optional denylist (useful when no allow pattern is set).
                         Default: ""

  ALLOWED_PATH_PTN       Whitelist for all file/directory operations. Anything not
                         matching is denied. Default (%s):
                         %s

  BLOCKED_PATH_PTN       Optional denylist (useful when no allow pattern is set).
                         Default: ""


  AIG_MODEL            Model name recorded in the network audit log written to stderr
                         for fetch_url, http_request, run_terminal_command and exec_command,
                         as <UTC-time>|<model>|<session-id>|<tool>|<args-json>.
                         MCP carries no model name on the wire, so the name comes from
                         the 'sub' claim of the -jwt-secret token when one authenticates
                         the request, and from this variable otherwise.
                         Default: "unknownmodel"
Default options:

`, runtime.GOOS, defaultAllowCmd, runtime.GOOS, defaultAllowPath)
	flag.PrintDefaults()
}

// buildServer registers all tool sets onto an MCPServer instance.
// buildServer registers all tool sets onto an MCPServer instance.
// For stdio mode, we chdir to the base workdir.
func buildServer(cfg config) *server.MCPServer {
	u.CheckErr(os.Chdir(cfg.workDir), "Can not chdir to work-dir "+cfg.workDir)

	// Export proxy environment variables if proxy is set
	// NOTE: We don't set these globally anymore because they affect npx/playwright startup.
	// Instead, proxy settings are handled per-tool where needed.
	if cfg.proxy != "" {
		proxyURL := "http://" + cfg.proxy
		// Only set for tools that explicitly need network access
		// Don't set globally as it affects npx subprocesses
		fmt.Fprintf(os.Stderr, "[PROXY] Proxy configured: %s (applied per-tool where needed)\n", proxyURL)
		
		// When using proxy, bypass the network firewall completely.
		// We delegate all network access to the proxy, so no filtering is needed.
		os.Setenv("ALLOWED_URL_OPEN", "1")
		// Also disable the always-deny belt for private/link-local addresses
		// by setting ALLOWED_URL_LOOPBACK to allow all internal addresses.
		os.Setenv("ALLOWED_URL_LOOPBACK", "true")
		fmt.Fprintf(os.Stderr, "[PROXY] Network firewall fully disabled — all network access delegated to proxy\n")
	}

	// AIG_DEBUG=1 traces every JSON-RPC request from accept to reply, so a hang
	// that leaves no log still records its own goroutine dump. The Hooks object is
	// shared with the transport; DbgHooks is a no-op unless debugging is on.
	dbgHooks := &server.Hooks{}
	DbgHooks(dbgHooks)

	s := server.NewMCPServer(
		"mcp-fetch-server",
		"1.0.0",
		server.WithToolCapabilities(true),
		server.WithResourceCapabilities(true, true),
		server.WithHooks(dbgHooks),
	)

	// Character-set sanitizer: value-level pass on every tools/call (unicode
	// blanks, soft hyphen, zero-width chars in the decoded arguments). The
	// wire-level pass (raw LF/CR/TAB inside string literals) is spliced into
	// each transport below, because by hook time a raw LF may already have
	// failed the envelope decode. See charset.go.
	addCharsetHooks(dbgHooks)

	if strings.Contains(cfg.toolSet, "all") || strings.Contains(cfg.toolSet, "postgres") {
		pg := NewPostgresManager()
		registerPostgresTools(s, pg)
	}

	if strings.Contains(cfg.toolSet, "all") || strings.Contains(cfg.toolSet, "octo") {
		octo := NewOctopusManager()
		registerOctopusTools(s, octo)
	}

	if strings.Contains(cfg.toolSet, "all") || strings.Contains(cfg.toolSet, "browser") {
		pwProxy, err := NewPlaywrightProxy()
		if err != nil {
			log.Printf("Warning: Playwright MCP unavailable: %v", err)
		} else {
			registerPlaywrightTools(s, pwProxy)
		}
	}

	if strings.Contains(cfg.toolSet, "all") || strings.Contains(cfg.toolSet, "godoc") {
		pwProxy, err := NewPlaywrightProxy()
		if err != nil {
			log.Printf("Warning: Playwright MCP unavailable: %v", err)
		} else {
			registerPlaywrightTools(s, pwProxy)
			registerGoDocTools(s, pwProxy)
		}
	}

	if strings.Contains(cfg.toolSet, "all") || strings.Contains(cfg.toolSet, "svg") {
		RegisterSVGTools(s, NewSVGToolManager())
	}

	if strings.Contains(cfg.toolSet, "all") || strings.Contains(cfg.toolSet, "rustdoc") {
		registerRustDocTools(s)
	}

	if strings.Contains(cfg.toolSet, "all") || strings.Contains(cfg.toolSet, "skills") {
		if sk, err := NewSkillsProxy(); err == nil {
			registerSkillsTools(s, sk)
		} else {
			log.Printf("[ERROR] can not NewSkillsProxy - %s\n", err.Error())
		}
	}

	if gmailCredentialFile != "" && (strings.Contains(cfg.toolSet, "all") || strings.Contains(cfg.toolSet, "gmail")) {
		gmailMngt, err := NewGmailToolManager(context.Background(), gmailCredentialFile, "mcp-gmail-token")
		if err == nil {
			registerGmailTools(s, gmailMngt)
		} else {
			fmt.Fprintf(os.Stderr, "[ERROR] Can not initiate gmail mamanger - %s\n", err.Error())
		}
	}

	if strings.Contains(cfg.toolSet, "all") || strings.Contains(cfg.toolSet, "confluence") {
		RegisterConfluenceTools(s)
	}

	println("[DEBUG] defaultAllowPath - ", defaultAllowPath)
	baseTool := BaseToolManager{ // Noticed very very strange behaviour of env var corruptions when using tmux
		AllowedTerminalCommandPattern: u.Getenv("ALLOWED_TERM_CMD_PTN", defaultAllowCmd),
		BlockedTerminalCommandPattern: u.Getenv("BLOCKED_TERM_CMD_PTN", ""),
		AllowedPathPattern:            defaultAllowPath,
		BlockedPathPattern:            u.Getenv("BLOCKED_PATH_PTN", ""),
	}
	println("[DEBUG] baseTool - ", u.JsonDump(baseTool, ""))

	// -net-allow-all is the CLI spelling of ALLOWED_URL_OPEN=1. We set the env var
	// rather than poking netPolicy directly so there is exactly ONE code path into
	// report-only mode (configureNetworkFirewall in network-firewall.go): same
	// allowRules reset, same loud [NET][WARN] line, same startup banner, same
	// always-deny belt. The firewall keeps auditing every target as
	// '<time>|<model>|<session>|NET|would-deny|<target>|<reason>' on stderr and
	// allows the call — it does not block.
	if cfg.netAllowAll {
		os.Setenv("ALLOWED_URL_OPEN", "1")
	}

	// Network firewall: read the URL policy and print the effective one, exactly
	// like ALLOWED_TERM_CMD_PTN is printed above. DENY BY DEFAULT with no
	// configuration: an unset ALLOWED_URL_PTN means the built-in allowlist of
	// documentation / package-registry / source-hosting domains is in force, so
	// the doc tools and `go`/`cargo`/`npm`/`pip`/`git` keep working while arbitrary
	// hosts (and cloud-metadata endpoints) are refused. ALLOWED_URL_PTN replaces
	// that list, ALLOWED_URL_ADD extends it, ALLOWED_URL_OPEN=1 is the explicit
	// opt out into report-only. See network-firewall.go for the full contract.
	println(configureNetworkFirewall())

	// Default tools to load
	registerBaseTool(s, &baseTool)
	registerTextTools(s, &TextToolManager{})

	if strings.Contains(cfg.toolSet, "all") || strings.Contains(cfg.toolSet, "terminal") {
		baseTool.registerTerminalTool(s)
	} else {
		registerExecTool(s, &baseTool)
	}

	// Result pass: sanitize tool OUTPUT text with the same character rules
	// (charset.go). Wrapped around every handler registered so far, so it
	// must run LAST in buildServer.
	registerCharsetResultSanitizer(s)

	return s
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		printVersionBuildInfo()
		os.Exit(0)
	}

	// Signal logger, on-demand stack dump (kill -QUIT) and stall watchdog.
	// Process-wide, so it belongs here rather than in a transport branch.
	InitDbg()

	cfg := parseArgs()
	s := buildServer(cfg)

	switch cfg.transport {
	case "stdio":
		log.Println("Starting MCP server (stdio transport)")
		// (ServeStdioSanitized below also splices in the charset wire pass —
		// raw LF/CR/TAB inside JSON string literals, see charset.go.)
		// InitDbg() registers TERM/INT/HUP for logging when AIG_DEBUG=1, which
		// removes Go's default "exit immediately" disposition for those signals.
		// Nothing else would act on them on this path, so a debug build under
		// stdio would ignore kill -15 — exactly the reported symptom. Exit on a
		// stop signal here; ServeStdio's own stdin loop ends when the parent
		// closes the pipe, which is the normal way a stdio server is stopped.
		go func() {
			sig := waitShutdownSignal()
			log.Printf("Signal %s received; exiting", sig)
			dbg("shutdown stdio signal=%s grace=%s (no drain: stdio has no listener)",
				sig.String(), shutdownGrace)
			os.Exit(0)
		}()
		if err := ServeStdioSanitized(s); err != nil {
			log.Fatalf("Server error: %v", err)
		}

	case "streamable", "streamablehttp":
		addr := fmt.Sprintf("%s:%d", cfg.host, cfg.port)
		
		// Create WorkdirManager for multi-workdir support
		wm := NewWorkdirManager(cfg.workDir)
		
		// Build the server with all tools registered
		// This server will be used for all workdirs
		baseServer := buildServer(cfg)
		
		// Create a single streamable HTTP server instance
		streamServer := server.NewStreamableHTTPServer(baseServer)
		
		// Handle /mcp/{workdir} routes
		http.HandleFunc(fmt.Sprintf("%s/mcp/", cfg.basePath), func(w http.ResponseWriter, r *http.Request) {
			// Extract workdir from path
			path := r.URL.Path
			
			// Check if path starts with /mcp/
			if strings.HasPrefix(path, "/mcp/") {
				// Extract workdir from /mcp/{workdir}
				workdirPath := strings.TrimPrefix(path, "/mcp/")
				parts := strings.Split(workdirPath, "/")
				workdir := parts[0]
				
				// Get or create session for this workdir
				session, err := wm.GetOrCreateSession(workdir)
				if err != nil {
					// Workdir is already occupied or error occurred
					w.WriteHeader(http.StatusConflict)
					w.Write([]byte(err.Error()))
					return
				}
				
				// Inject workdir context into request
				wdirCtx := WorkdirContext{Dir: session.Fullpath}
				r = r.WithContext(context.WithValue(r.Context(), "workdir", wdirCtx))
			}
			
			// Let the streamable server handle the request
			streamServer.ServeHTTP(w, r)
		})

		// Wrap with CORS middleware
		corsHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS, DELETE")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, Accept, Mcp-Session-Id, Last-Event-ID, Mcp-Protocol-Version")
			w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id")

			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}

			// Handle the request
			path := r.URL.Path
			if strings.HasPrefix(path, "/mcp/") {
				workdirPath := strings.TrimPrefix(path, "/mcp/")
				parts := strings.Split(workdirPath, "/")
				workdir := parts[0]
				
				session, err := wm.GetOrCreateSession(workdir)
				if err != nil {
					w.WriteHeader(http.StatusConflict)
					w.Write([]byte(err.Error()))
					return
				}
				
				wdirCtx := WorkdirContext{Dir: session.Fullpath}
				r = r.WithContext(context.WithValue(r.Context(), "workdir", wdirCtx))
			}
			
			streamServer.ServeHTTP(w, r)
		})

		// -jwt-secret makes every JSON-RPC request on this listener prove itself
		// with Authorization: Bearer <jwt>. Wrapped outside CORS so the preflight
		// (browsers strip Authorization from OPTIONS) still gets its normal
		// 204 and only the real request is required to authenticate.
		// stdio transport is deliberately left unauthenticated: no header there.
		listenHandler := http.Handler(corsHandler)
		if jwtSecret != "" {
			listenHandler = jwtGuard(corsHandler)
			log.Printf("  Auth: JWT (HS256) required; 'sub' = audit-log model name")
		} else {
			log.Printf("  Auth: off (no -jwt-secret)")
		}
		// Outermost layer: log the raw request net/http dispatched and the status
		// we actually wrote, so a request that never gets an http-out line is
		// provably stuck below this point.
		listenHandler = DbgHTTP(listenHandler)
		// Charset wire pass: repair raw LF/CR/TAB inside JSON string literals
		// before the streamable transport decodes the envelope (charset.go).
		// Sits outside DbgHTTP so the http-in/out lines show the repaired
		// request, matching what the server actually processed.
		listenHandler = SanitizeTransport(listenHandler)

		log.Printf("Starting MCP server (Streamable HTTP + CORS) on http://%s/mcp/{workdir}", addr)
		log.Printf("  Workdir base: %s", cfg.workDir)

		// ListenAndServe in a goroutine so a signal can end the process.
		//
		// The reported symptom "kill -15 does not work, need -9" is mostly an
		// artefact of how the server is started — TERM delivered to a wrapper
		// (go run, a shell, a supervisor) never reaches this process, and the
		// only way to be sure is SIGKILL. Owning the signal here means:
		//
		//   * the listener closes, so the port is free immediately;
		//   * an in-flight tool call gets a short grace period;
		//   * and if that call is parked in a wedged exec, we stop waiting for it
		//     instead of hanging until something external -9s us.
		//
		// Note Shutdown() waits for open connections, and a streamable client
		// keeps a long-lived SSE GET open — so the grace period is deliberately
		// short and we exit regardless of what it returns. Forcing the exit is
		// the difference between "TERM works" and "TERM works, but only after the
		// last client hangs up".
		srv := &http.Server{Addr: addr, Handler: listenHandler}
		serveErr := make(chan error, 1)
		go func() { serveErr <- srv.ListenAndServe() }()

		sig := waitShutdownSignal()
		log.Printf("Signal %s received; shutting down (grace %s)", sig, shutdownGrace)
		dbg("shutdown begin signal=%s", sig.String())

		ctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			log.Printf("Shutdown incomplete (%v); exiting anyway", err)
			dbg("shutdown incomplete err=%v", err)
		}
		select {
		case err := <-serveErr:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Fatalf("Streamable HTTP server error: %v", err)
			}
		default:
		}
		log.Printf("Stopped.")

	default:
		fmt.Fprintf(os.Stderr, "Unknown transport %q — valid values: \"stdio\", \"streamable\"\n", cfg.transport)
		printUsage()
		os.Exit(1)
	}
}

// Note: handleMCPRequest is no longer needed as the workdir context is injected
// in the http.HandleFunc handlers before calling streamServer.ServeHTTP
