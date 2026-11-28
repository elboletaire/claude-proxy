package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/p4u/claude-proxy/internal/admin"
	"github.com/p4u/claude-proxy/internal/claudioapi"
	"github.com/p4u/claude-proxy/internal/codexgateway"
	"github.com/p4u/claude-proxy/internal/creds"
	"github.com/p4u/claude-proxy/internal/ingest"
	"github.com/p4u/claude-proxy/internal/pool"
	"github.com/p4u/claude-proxy/internal/prettylog"
	"github.com/p4u/claude-proxy/internal/provider"
	"github.com/p4u/claude-proxy/internal/proxy"
	"github.com/p4u/claude-proxy/internal/store"
	"github.com/p4u/claude-proxy/internal/tui"
	"github.com/p4u/claude-proxy/internal/usage"
	"github.com/p4u/claude-proxy/internal/usertoken"
	"github.com/p4u/claude-proxy/internal/webui"
)

const helpText = `claude-proxy — sticky multi-subscription proxy for Claude Code

Usage:
  claude-proxy serve [flags]
  claude-proxy users create           --name NAME [--email ADDR] [--db PATH]
  claude-proxy users list             [--db PATH]
  claude-proxy users email <id> <addr> [--db PATH]
  claude-proxy users stats [<id>]     [--period 1h|6h|24h|7d|30d] [--db PATH]
  claude-proxy users token <id>       [--db PATH]
  claude-proxy users disable <id>     [--db PATH]
  claude-proxy users enable <id>      [--db PATH]
  claude-proxy users rm <id>          [--db PATH]
  claude-proxy users refresh <id>     [--db PATH]
  claude-proxy users limit <id>       --tokens 1M --window 24h | --none [--db PATH]
  claude-proxy users subagents <id> on|off [--db PATH]   # subagents on their own subscriptions (default on)
  claude-proxy plugins list|set|enable|disable|delete|env …  [--db PATH]
                                   # plugins served to claudio; 'plugins' alone for help
  claude-proxy tui                 [--db PATH]   # interactive management UI
  claude-proxy creds import        --from FILE [--label NAME] [--weight N]
  claude-proxy creds add-key       --provider glm|mimo|privatemode [--endpoint sgp|https://…]
                                   [--key KEY] [--label NAME] [--plan TIER] [--weight N]
                                                 # omit --key to read it from stdin
  claude-proxy creds update <id>   --from FILE   # replace tokens from a fresh login
  claude-proxy creds export        [--db PATH]   # JSONL to stdout
  claude-proxy creds import-bulk   [--db PATH]   # JSONL from stdin
  claude-proxy creds add-custom    --url URL [--key KEY] [--label NAME] [--model ID]...
                                                 # any Anthropic-compatible host; probed automatically
  claude-proxy creds set-endpoint <id> <name|https://url>   # move a key to another cluster
  claude-proxy creds list
  claude-proxy creds usage [<id>]
  claude-proxy creds usage-history [--period 1h|6h|24h|7d|30d] [<id>]
  claude-proxy creds disable <id>
  claude-proxy creds enable <id>      # also lifts an automatic suspension
  claude-proxy creds rm <id>
  claude-proxy creds refresh <id>
  claude-proxy creds set-weight <id> <weight>

Run 'claude-proxy <cmd> -h' for flags.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, helpText)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "serve":
		runServe(os.Args[2:])
	case "tui":
		runTUI(os.Args[2:])
	case "creds":
		runCreds(os.Args[2:])
	case "users":
		runUsers(os.Args[2:])
	case "plugins":
		os.Exit(runPlugins(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	case "-h", "--help", "help":
		fmt.Print(helpText)
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n%s", os.Args[1], helpText)
		os.Exit(2)
	}
}

// isTruthy reports whether an env-style string means "on".
func isTruthy(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// envIntDefault parses an integer env var, returning def when unset/empty or
// unparseable. Used for flag defaults sourced from the environment.
func envIntDefault(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func isTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	st, err := f.Stat()
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeCharDevice != 0
}

func openDB(path string) *store.DB {
	db, err := store.Open(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open db %s: %v\n", path, err)
		os.Exit(1)
	}
	return db
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", ":8787", "listen address")
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	authToken := fs.String("auth-token", os.Getenv("CLAUDE_PROXY_AUTH_TOKEN"),
		"shared bearer token (env CLAUDE_PROXY_AUTH_TOKEN). empty disables auth.")
	uiPassword := fs.String("ui-password", os.Getenv("CLAUDE_PROXY_UI_PASSWORD"),
		"web UI password (env CLAUDE_PROXY_UI_PASSWORD). empty disables the UI unless single sign-on (CLAUDE_PROXY_OAUTH_*) is configured, which replaces it.")
	promptRetentionDays := fs.Int("prompt-retention-days", envIntDefault("CLAUDE_PROXY_PROMPT_RETENTION_DAYS", 7),
		"days to retain captured user prompts (env CLAUDE_PROXY_PROMPT_RETENTION_DAYS). 0 disables prompt capture.")
	_ = fs.String("on-limited", "passthrough", "behavior when pinned credential is limited")
	logLevel := fs.String("log-level", "info", "log level: debug|info|warn|error")
	logFormat := fs.String("log-format", "auto", "log format: auto|pretty|text|json")
	logColor := fs.String("log-color", "auto", "log color: auto|always|never")

	// The flag default is on; a non-empty CLAUDE_PROXY_REBALANCE_SESSIONS
	// overrides it (unset/empty keeps it enabled).
	rebalanceDefault := true
	if v, ok := os.LookupEnv("CLAUDE_PROXY_REBALANCE_SESSIONS"); ok && strings.TrimSpace(v) != "" {
		rebalanceDefault = isTruthy(v)
	}
	rebalanceSessions := fs.Bool("rebalance-sessions", rebalanceDefault,
		"proactive Anthropic long-session rebalance with API header notice (env CLAUDE_PROXY_REBALANCE_SESSIONS); 0 disables.")
	expiryDefault := strings.TrimSpace(os.Getenv("CLAUDE_PROXY_EXPIRY_POLICY"))
	if expiryDefault == "" {
		expiryDefault = "shadow"
	}
	expiryPolicy := fs.String("expiry-policy", expiryDefault, "weekly expiry forecasts: off|shadow (env CLAUDE_PROXY_EXPIRY_POLICY); never changes routing")
	_ = fs.Parse(args)
	if *expiryPolicy != "off" && *expiryPolicy != "shadow" {
		fmt.Fprintln(os.Stderr, "expiry-policy must be off or shadow; live enforcement is not available")
		os.Exit(1)
	}

	db := openDB(*dbPath)
	defer db.Close()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// --- logger setup ---
	var lvl slog.Level
	switch *logLevel {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	hopts := &slog.HandlerOptions{Level: lvl}
	tty := isTerminal(os.Stderr)
	format := *logFormat
	if format == "auto" {
		if tty {
			format = "pretty"
		} else {
			format = "json"
		}
	}
	useColor := false
	switch *logColor {
	case "always":
		useColor = true
	case "never":
		useColor = false
	default:
		useColor = format == "pretty"
	}
	var handler slog.Handler
	switch format {
	case "json":
		handler = slog.NewJSONHandler(os.Stderr, hopts)
	case "text":
		handler = slog.NewTextHandler(os.Stderr, hopts)
	default:
		handler = prettylog.New(os.Stderr, &prettylog.Options{Level: lvl, Color: useColor})
	}
	logger := slog.New(handler)

	r := creds.NewRefresher(db)
	r.SetLogger(logger)
	go r.Loop(ctx)

	codexClient, err := codexgateway.New(codexgateway.Config{
		BaseURL:       os.Getenv("CLAUDE_PROXY_CODEX_BASE_URL"),
		APIKey:        os.Getenv("CLAUDE_PROXY_CODEX_API_KEY"),
		ManagementKey: os.Getenv("CLAUDE_PROXY_CODEX_MANAGEMENT_KEY"),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "configure OpenAI Codex gateway: %v\n", err)
		os.Exit(1)
	}
	if err := codexgateway.ReconcileCredential(ctx, db, codexClient); err != nil {
		fmt.Fprintf(os.Stderr, "reconcile OpenAI Codex gateway: %v\n", err)
		os.Exit(1)
	}
	if codexClient != nil {
		logger.Info("CLIProxyAPI sidecar enabled (OpenAI Codex, Google Gemini)", "base_url", codexClient.BaseURL())
		go codexgateway.RebalanceLoop(ctx, db, codexClient, logger, 90*time.Second)
	}

	p := pool.NewWithLogger(db, logger)
	go p.Janitor(ctx)
	go p.RoutingLoop(ctx, *expiryPolicy == "shadow")
	logger.Info("weekly expiry policy configured", "mode", *expiryPolicy, "enforcement", false)

	go usage.NewPoller(db, logger).Loop(ctx)

	proxyH := proxy.New(db, p, r, logger)
	// Proactive Anthropic long-session rebalance: enabled by default; an
	// operator can turn it off with --rebalance-sessions=false or
	// CLAUDE_PROXY_REBALANCE_SESSIONS=0. Resource affinity applies either way.
	proxyH.RebalanceSessions = *rebalanceSessions
	if *rebalanceSessions {
		logger.Info("anthropic long-session rebalance enabled")
	}
	// [1m] model-discovery augmentation is on by default; CLAUDE_PROXY_MODELS_1M=0 disables it.
	if v, ok := os.LookupEnv("CLAUDE_PROXY_MODELS_1M"); ok {
		proxyH.Augment1M = isTruthy(v)
	}
	proxyH.PromptRetentionDays = *promptRetentionDays
	proxyH.Sidecar = codexClient
	if *promptRetentionDays > 0 {
		go proxy.PromptJanitor(ctx, db, *promptRetentionDays, logger)
		logger.Info("prompt logging enabled", "retention_days", *promptRetentionDays)
	}
	// Warm the model catalogue immediately so the claudio API can serve
	// /v1/claudio/models and /v1/claudio/config without waiting for the first
	// client GET /v1/models request.  The goroutine refreshes on every TTL.
	proxyH.StartCatalogueRefresh(ctx)
	adminH := admin.New(db)

	mux := http.NewServeMux()
	// The claudio API is registered before the /v1/ catch-all so that
	// ServeMux's longest-prefix rule routes /v1/claudio/* to the local handler.
	// WrapHandler adds a pre-routing guard that intercepts requests whose
	// raw/escaped path starts with "/v1/claudio" BEFORE ServeMux canonicalises
	// the path — this prevents bypasses via percent-encoded slashes, dot
	// segments, and adjacent-prefix paths such as /v1/claudiox.
	claudioH := claudioapi.New(mux, db, proxyH)
	claudioH.SetSessions(proxyH.Sessions)
	claudioH.SetPool(p)
	mux.Handle("/v1/", proxyH)
	// OpenAI-compatible API (Chat Completions) for non-Claude-Code agents.
	mux.Handle(proxy.OpenAIBasePath+"/", proxyH)
	mux.Handle("/admin/", adminH)
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	sso, err := ssoFromEnv()
	if err != nil {
		// A half-configured SSO must not quietly fall back to the password.
		fmt.Fprintf(os.Stderr, "web UI single sign-on: %v\n", err)
		os.Exit(1)
	}
	memberTokens, memberWindow, err := parseDefaultLimit(os.Getenv("CLAUDIO_DEFAULT_LIMIT"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "CLAUDIO_DEFAULT_LIMIT: %v\n", err)
		os.Exit(1)
	}
	// claudio's browser login needs SSO: the member approves the code on
	// /claudio/login after signing in. Without SSO both login routes are 404.
	var logins webui.LoginApprover
	if sso != nil {
		l := claudioapi.NewLogins(sso.LoginURL())
		claudioH.SetLogins(l)
		go l.Run(ctx)
		logins = l
		logger.Info("claudio browser login enabled", "verify_url", sso.LoginURL(),
			"default_limit_tokens", memberTokens, "default_limit_window_s", memberWindow)
	}
	uiEnabled := *uiPassword != "" || sso != nil
	if uiEnabled {
		secureCookies := isTruthy(os.Getenv("CLAUDE_PROXY_UI_SECURE_COOKIES"))
		uiH := webui.NewWithOptions(db, r, webui.Options{
			Password: *uiPassword, SSO: sso, SecureCookies: secureCookies, Codex: codexClient,
			Logins:       logins,
			DefaultLimit: webui.MemberLimit{OutputTokens: memberTokens, WindowSeconds: memberWindow},
		})
		// The UI owns the root: reserved prefixes (/v1/, /openai/v1/, /admin/, /health) are
		// registered above and win by ServeMux's longest-match rule; everything
		// else (static assets, SPA deep links, /api/*, /auth/*, legacy /ui
		// redirect) falls through to the web UI handler.
		mux.Handle("/", uiH)
		login := "password"
		if sso != nil {
			login = "sso"
			if *uiPassword != "" {
				logger.Warn("web UI password ignored: single sign-on is configured")
			}
			if !sso.HasAdminList() {
				logger.Warn("CLAUDE_PROXY_OAUTH_ALLOWED_EMAILS is empty: every account that can sign in is a web UI administrator; set it before enabling claudio browser login")
			}
		}
		logger.Info("web UI enabled", "path", "/", "login", login, "secure_cookies", secureCookies)
	}

	if *authToken != "" {
		logger.Info("downstream auth enabled (Authorization: Bearer / x-api-key)")
	} else {
		logger.Warn("downstream auth disabled — anyone reaching this proxy can use your credentials")
	}

	// AuthMiddleware wraps the namespace guard, which in turn wraps the mux.
	// Request flow: AuthMiddleware → WrapHandler (raw-path guard) → ServeMux.
	srv := &http.Server{
		Addr:    *addr,
		Handler: proxy.AuthMiddleware(*authToken, db, uiEnabled, claudioH.WrapHandler(mux)),
	}
	go func() {
		<-ctx.Done()
		shutdown, c2 := context.WithTimeout(context.Background(), 5*time.Second)
		defer c2()
		_ = srv.Shutdown(shutdown)
	}()

	logger.Info("serving", "addr", *addr, "db", *dbPath)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fmt.Fprintf(os.Stderr, "listen: %v\n", err)
		os.Exit(1)
	}
}

// ssoFromEnv reads the web UI's single sign-on settings. SSO is on when
// CLAUDE_PROXY_OAUTH_CLIENT_ID is set and then replaces the password login;
// unset, it returns nil and the password login applies. They are read from
// the environment only, never flags, so the client secret stays out of ps.
//
// CLAUDE_PROXY_OAUTH_ALLOWED_EMAILS lists the administrators (empty: every
// signed-in user is one); CLAUDE_PROXY_LOGIN_DOMAINS lists the domains whose
// verified accounts may sign in at all (default vocdoni.org).
func ssoFromEnv() (*webui.SSO, error) {
	clientID := strings.TrimSpace(os.Getenv("CLAUDE_PROXY_OAUTH_CLIENT_ID"))
	if clientID == "" {
		return nil, nil
	}
	return webui.NewSSO(webui.SSOConfig{
		Issuer:       strings.TrimSpace(os.Getenv("CLAUDE_PROXY_OAUTH_ISSUER")),
		ClientID:     clientID,
		ClientSecret: os.Getenv("CLAUDE_PROXY_OAUTH_CLIENT_SECRET"),
		RedirectURL:  strings.TrimSpace(os.Getenv("CLAUDE_PROXY_OAUTH_REDIRECT_URL")),
		CookieKeys:   os.Getenv("CLAUDE_PROXY_OAUTH_COOKIE_KEYS"),
		AdminEmails:  splitList(os.Getenv("CLAUDE_PROXY_OAUTH_ALLOWED_EMAILS")),
		LoginDomains: splitList(os.Getenv("CLAUDE_PROXY_LOGIN_DOMAINS")),
		Insecure:     isTruthy(os.Getenv("CLAUDE_PROXY_OAUTH_INSECURE")),
	})
}

// splitList splits a comma-separated env value, dropping empty items.
func splitList(v string) []string {
	var out []string
	for e := range strings.SplitSeq(v, ",") {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, e)
		}
	}
	return out
}

func runTUI(args []string) {
	fs := flag.NewFlagSet("tui", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args)
	db := openDB(*dbPath)
	defer db.Close()
	r := creds.NewRefresher(db)
	if err := tui.Run(db, r); err != nil {
		fmt.Fprintf(os.Stderr, "tui: %v\n", err)
		os.Exit(1)
	}
}

func runCreds(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "creds: missing subcommand (import|add-key|add-custom|set-endpoint|update|export|import-bulk|list|usage|usage-history|disable|enable|rm|refresh|set-weight)")
		os.Exit(2)
	}
	ctx := context.Background()
	switch args[0] {
	case "import":
		credsImport(ctx, args[1:])
	case "add-key":
		credsAddKey(ctx, args[1:])
	case "set-endpoint":
		credsSetEndpoint(ctx, args[1:])
	case "add-custom":
		credsAddCustom(ctx, args[1:])
	case "update":
		credsUpdate(ctx, args[1:])
	case "export":
		credsExport(ctx, args[1:])
	case "import-bulk":
		credsImportBulk(ctx, args[1:])
	case "list":
		credsList(ctx, args[1:])
	case "usage":
		credsUsage(ctx, args[1:])
	case "usage-history":
		credsUsageHistory(ctx, args[1:])
	case "disable":
		credsDisable(ctx, args[1:])
	case "enable":
		credsEnable(ctx, args[1:])
	case "rm":
		credsRm(ctx, args[1:])
	case "refresh":
		credsRefresh(ctx, args[1:])
	case "set-weight":
		credsSetWeight(ctx, args[1:])
	default:
		fmt.Fprintf(os.Stderr, "creds: unknown subcommand %q\n", args[0])
		os.Exit(2)
	}
}

func credsImport(ctx context.Context, args []string) {
	fs := flag.NewFlagSet("creds import", flag.ExitOnError)
	from := fs.String("from", "", "path to .credentials.json (Claude Code subscription OAuth)")
	label := fs.String("label", "", "label for this credential")
	weight := fs.Int("weight", 0, "round-robin weight (>=1; 0 = derive from subscriptionType)")
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args)
	if *from == "" {
		fmt.Fprintln(os.Stderr, "--from is required")
		os.Exit(2)
	}
	db := openDB(*dbPath)
	defer db.Close()
	c, err := ingest.Import(ctx, db, *from, *label, *weight)
	if err != nil {
		fmt.Fprintf(os.Stderr, "import: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("imported %s  label=%q  sub=%s  weight=%d  expires=%s\n",
		c.ID, c.Label, c.SubscriptionType, c.Weight, c.ExpiresAt.Format(time.RFC3339))
}

func credsUpdate(ctx context.Context, args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "creds update <id> --from FILE")
		os.Exit(2)
	}
	id := args[0]
	fs := flag.NewFlagSet("creds update", flag.ExitOnError)
	from := fs.String("from", "", "path to a fresh .credentials.json (Claude Code re-login)")
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args[1:])
	if *from == "" {
		fmt.Fprintln(os.Stderr, "--from is required")
		os.Exit(2)
	}
	db := openDB(*dbPath)
	defer db.Close()
	c, err := ingest.UpdateFromFile(ctx, db, id, *from)
	if err != nil {
		fmt.Fprintf(os.Stderr, "update: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("updated %s  label=%q  sub=%s  status=%s  expires=%s\n",
		c.ID, c.Label, c.SubscriptionType, string(c.Status), c.ExpiresAt.Format(time.RFC3339))
}

// credsAddKey adds a static API-key credential (currently GLM). OAuth
// subscriptions keep using `creds import` with a .credentials.json.
func credsAddKey(ctx context.Context, args []string) {
	fs := flag.NewFlagSet("creds add-key", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	prov := fs.String("provider", string(provider.GLM), "provider id (glm, mimo or privatemode)")
	key := fs.String("key", "", "API key (omit to read from stdin)")
	label := fs.String("label", "", "display label (defaults to the provider id)")
	plan := fs.String("plan", "", "plan tier label, e.g. lite|pro|max (display only)")
	endpoint := fs.String("endpoint", "", "endpoint name (e.g. sgp|ams|cn) or full https:// URL; empty = provider default")
	weight := fs.Int("weight", 0, "selection weight (0 = provider default)")
	_ = fs.Parse(args)

	apiKey := strings.TrimSpace(*key)
	if apiKey == "" {
		// Reading from stdin keeps the key out of the shell history and out of
		// the process list, where a --key flag would be visible to any local
		// user via `ps`.
		raw, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "add-key: read stdin: %v\n", err)
			os.Exit(1)
		}
		apiKey = strings.TrimSpace(string(raw))
	}

	db := openDB(*dbPath)
	defer db.Close()

	fmt.Fprintf(os.Stderr, "verifying key with %s...\n", provider.Get(provider.ID(*prov)).Name)
	c, err := ingest.ImportKey(ctx, db, provider.ID(*prov), *label, *plan, apiKey, *endpoint, *weight)
	if err != nil {
		fmt.Fprintf(os.Stderr, "add-key: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("added %s  provider=%s  label=%s  endpoint=%s  weight=%d\n",
		c.ID, c.Provider, c.Label, provider.ResolveBaseURL(c.Provider, c.BaseURL), c.Weight)
}

// credsAddCustom probes an arbitrary Anthropic-compatible host and adds it.
// Everything the host will tell us is discovered rather than asked for; --model
// is only needed when the discovered catalogue is wrong or incomplete.
func credsAddCustom(ctx context.Context, args []string) {
	fs := flag.NewFlagSet("creds add-custom", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	rawURL := fs.String("url", "", "base URL of the Anthropic-compatible host")
	key := fs.String("key", "", "API key (omit to read from stdin; empty if the host needs none)")
	label := fs.String("label", "", "display label (defaults to the host name)")
	weight := fs.Int("weight", 0, "selection weight (0 = default)")
	var modelFlags multiFlag
	fs.Var(&modelFlags, "model", "model ID to serve (repeatable; overrides discovery)")
	_ = fs.Parse(args)

	if strings.TrimSpace(*rawURL) == "" {
		fmt.Fprintln(os.Stderr, "usage: creds add-custom --url http://host:port [--key KEY] [--model ID]...")
		os.Exit(2)
	}
	apiKey := strings.TrimSpace(*key)
	if apiKey == "" && !isTerminal(os.Stdin) {
		raw, _ := io.ReadAll(os.Stdin)
		apiKey = strings.TrimSpace(string(raw))
	}

	db := openDB(*dbPath)
	defer db.Close()

	var models []creds.Model
	for _, m := range modelFlags {
		models = append(models, creds.Model{ID: m, DisplayName: m})
	}

	fmt.Fprintf(os.Stderr, "probing %s...\n", *rawURL)
	c, probe, err := ingest.ImportCustomHost(ctx, db, *label, *rawURL, apiKey, models, *weight)
	printProbe(probe)
	if err != nil {
		fmt.Fprintf(os.Stderr, "add-custom: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("added %s  label=%s  url=%s  models=%d\n",
		c.ID, c.Label, c.BaseURL, len(c.Models))
}

// printProbe reports what the host actually supports, so an operator can see
// why a capability is missing rather than guessing.
func printProbe(p ingest.Probe) {
	yn := func(b bool) string {
		if b {
			return "yes"
		}
		return "no"
	}
	fmt.Fprintf(os.Stderr, "  reachable      %s\n", yn(p.OK))
	if p.Error != "" {
		fmt.Fprintf(os.Stderr, "  error          %s\n", p.Error)
	}
	fmt.Fprintf(os.Stderr, "  auth enforced  %s\n", yn(p.AuthRequired))
	fmt.Fprintf(os.Stderr, "  /v1/models     %s\n", yn(p.HasModelsAPI))
	fmt.Fprintf(os.Stderr, "  count_tokens   %s\n", yn(p.HasCountTokens))
	if p.ReportedModel != "" {
		fmt.Fprintf(os.Stderr, "  reports model  %s\n", p.ReportedModel)
	}
	for _, m := range p.Models {
		ctxw := "context unknown"
		if m.ContextWindow > 0 {
			ctxw = fmt.Sprintf("context %d", m.ContextWindow)
		}
		fmt.Fprintf(os.Stderr, "  model          %s (%s)\n", m.ID, ctxw)
	}
}

// multiFlag collects a repeatable string flag.
type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// credsSetEndpoint moves an API-key credential to another endpoint. The key is
// re-verified against the new one before anything is written.
func credsSetEndpoint(ctx context.Context, args []string) {
	// Positionals first, flags after — matching the other creds subcommands.
	// Go's flag package stops at the first non-flag argument, so parsing the
	// whole slice would silently ignore a trailing --db and hit the default DB.
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: creds set-endpoint <id> <name|https://url> [--db PATH]")
		listEndpoints()
		os.Exit(2)
	}
	fs := flag.NewFlagSet("creds set-endpoint", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args[2:])

	db := openDB(*dbPath)
	defer db.Close()

	c, err := ingest.UpdateKeyEndpoint(ctx, db, args[0], args[1])
	if err != nil {
		fmt.Fprintf(os.Stderr, "set-endpoint: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("%s now uses %s (status %s)\n",
		c.ID, provider.ResolveBaseURL(c.Provider, c.BaseURL), c.Status)
}

// listEndpoints prints the presets, since a bare "unknown endpoint" error is
// not much help without them.
func listEndpoints() {
	fmt.Fprintln(os.Stderr, "\npresets (a full https:// URL is also accepted):")
	for _, p := range provider.All() {
		if len(p.Endpoints) == 0 {
			continue
		}
		fmt.Fprintf(os.Stderr, "  %s:\n", p.Name)
		for _, e := range p.Endpoints {
			fmt.Fprintf(os.Stderr, "    %-8s %s\n", e.Name, e.URL)
		}
	}
}

func credsList(ctx context.Context, args []string) {
	fs := flag.NewFlagSet("creds list", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args)
	db := openDB(*dbPath)
	defer db.Close()
	if err := printCreds(ctx, db, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "list: %v\n", err)
		os.Exit(1)
	}
}

// printCreds writes the credentials table behind `creds list`.
func printCreds(ctx context.Context, db *store.DB, w io.Writer) error {
	list, err := creds.List(ctx, db)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Fprintln(w, "(no credentials)")
		return nil
	}
	fmt.Fprintf(w, "%-30s  %-9s  %-10s  %-6s  %3s  %-9s  %-25s  %-25s  %-25s  %5s/%5s/%5s  %s\n",
		"ID", "PROVIDER", "LABEL", "SUB", "WT", "STATUS", "EXPIRES", "LOGIN_ENDS", "REFRESH_UNTIL", "REQ", "OK", "ERR", "LAST_REQ")
	for _, c := range list {
		lastReq := "-"
		if c.LastRequestAt != nil {
			lastReq = c.LastRequestAt.Format(time.RFC3339)
		}
		// API keys carry a synthetic far-future expiry that would only be
		// noise in a listing; show it as "never" instead of a date in 2126.
		expires := c.ExpiresAt.Format(time.RFC3339)
		if !provider.Get(c.Provider).Refreshable {
			expires = "never (api key)"
		}
		loginEnds, refreshUntil := "-", "-"
		if t, ok := c.LoginEndsAt(); ok {
			loginEnds = t.Format(time.RFC3339)
		}
		if !c.RefreshExpiresAt.IsZero() {
			refreshUntil = c.RefreshExpiresAt.Format(time.RFC3339)
		}
		fmt.Fprintf(w, "%-30s  %-9s  %-10s  %-6s  %3d  %-9s  %-25s  %-25s  %-25s  %5d/%5d/%5d  %s\n",
			c.ID, provider.Get(c.Provider).ID, c.Label, c.SubscriptionType, c.Weight, string(c.Status),
			expires, loginEnds, refreshUntil,
			c.RequestCount, c.SuccessCount, c.ErrorCount, lastReq)
		if c.Status == creds.StatusSuspended {
			fmt.Fprintf(w, "  ↳ suspended %s: %s\n", c.StatusSince.Format(time.RFC3339), c.StatusReason)
		}
	}
	return nil
}

func credsDisable(ctx context.Context, args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "creds disable <id>")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("creds disable", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args[1:])
	db := openDB(*dbPath)
	defer db.Close()
	if err := creds.SetStatus(ctx, db, args[0], creds.StatusDisabled); err != nil {
		fmt.Fprintf(os.Stderr, "disable: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("disabled", args[0])
}

// credsEnable sets a credential back to active. It clears an automatic
// suspension too, which is the only way one ends short of a successful request.
func credsEnable(ctx context.Context, args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "creds enable <id>")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("creds enable", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args[1:])
	db := openDB(*dbPath)
	defer db.Close()
	if err := creds.SetStatus(ctx, db, args[0], creds.StatusActive); err != nil {
		fmt.Fprintf(os.Stderr, "enable: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("enabled", args[0])
}

func credsRm(ctx context.Context, args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "creds rm <id>")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("creds rm", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args[1:])
	db := openDB(*dbPath)
	defer db.Close()
	if err := creds.Delete(ctx, db, args[0]); err != nil {
		fmt.Fprintf(os.Stderr, "rm: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("removed", args[0])
}

func credsSetWeight(ctx context.Context, args []string) {
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "creds set-weight <id> <weight>")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("creds set-weight", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args[2:])
	w, err := strconv.Atoi(args[1])
	if err != nil || w < 1 {
		fmt.Fprintln(os.Stderr, "weight must be a positive integer")
		os.Exit(2)
	}
	db := openDB(*dbPath)
	defer db.Close()
	if err := creds.SetWeight(ctx, db, args[0], w); err != nil {
		fmt.Fprintf(os.Stderr, "set-weight: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("set weight %d on %s\n", w, args[0])
}

func credsRefresh(ctx context.Context, args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "creds refresh <id>")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("creds refresh", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args[1:])
	db := openDB(*dbPath)
	defer db.Close()
	if err := refreshCred(ctx, db, args[0], os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "refresh: %v\n", err)
		os.Exit(1)
	}
}

// refreshCred runs `creds refresh`: the token endpoint is called only for a
// token near expiry or a revoked login, so a working token is reported as
// skipped rather than downgraded.
func refreshCred(ctx context.Context, db *store.DB, id string, w io.Writer) error {
	c, refreshed, err := creds.NewRefresher(db).Refresh(ctx, id)
	if err != nil {
		return err
	}
	if !refreshed {
		fmt.Fprintf(w, "skipped %s: access token valid until %s\n", c.ID, c.ExpiresAt.Format(time.RFC3339))
		return nil
	}
	fmt.Fprintf(w, "refreshed %s expires=%s\n", c.ID, c.ExpiresAt.Format(time.RFC3339))
	return nil
}

// exportLine is the JSONL format used by creds export / import-bulk.
// It embeds the claudeAiOauth structure that ingest.Import expects, plus
// label and weight metadata so a round-trip preserves the full configuration.
type exportLine struct {
	Label  string `json:"label"`
	Weight int    `json:"weight"`
	// claudeAiOauth mirrors internal/ingest credFile.ClaudeAiOauth.
	ClaudeAiOauth struct {
		AccessToken      string   `json:"accessToken"`
		RefreshToken     string   `json:"refreshToken"`
		ExpiresAt        int64    `json:"expiresAt"` // milliseconds
		Scopes           []string `json:"scopes"`
		SubscriptionType string   `json:"subscriptionType"`
		RateLimitTier    string   `json:"rateLimitTier"`

		// RefreshTokenExpiresAt is the stored login deadline (ms), omitted when unknown.
		RefreshTokenExpiresAt int64 `json:"refreshTokenExpiresAt,omitempty"`
	} `json:"claudeAiOauth"`
}

// credsExport dumps all credentials to stdout as JSONL (one JSON object per line).
// Redirect the output to a file to create a backup:
//
//	claude-proxy creds export --db ./proxy.db > backup.jsonl
func credsExport(ctx context.Context, args []string) {
	fs := flag.NewFlagSet("creds export", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args)
	db := openDB(*dbPath)
	defer db.Close()
	if err := exportCreds(ctx, db, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "export: %v\n", err)
		os.Exit(1)
	}
}

// exportCreds writes every credential to w as one exportLine per line.
func exportCreds(ctx context.Context, db *store.DB, w io.Writer) error {
	list, err := creds.List(ctx, db)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(w)
	for _, c := range list {
		var line exportLine
		line.Label = c.Label
		line.Weight = c.Weight
		line.ClaudeAiOauth.AccessToken = c.AccessToken
		line.ClaudeAiOauth.RefreshToken = c.RefreshToken
		line.ClaudeAiOauth.ExpiresAt = c.ExpiresAt.UnixMilli()
		if !c.RefreshExpiresAt.IsZero() {
			line.ClaudeAiOauth.RefreshTokenExpiresAt = c.RefreshExpiresAt.UnixMilli()
		}
		line.ClaudeAiOauth.Scopes = []string{"user:inference", "user:profile"}
		line.ClaudeAiOauth.SubscriptionType = c.SubscriptionType
		line.ClaudeAiOauth.RateLimitTier = c.RateLimitTier
		if err := enc.Encode(line); err != nil {
			return fmt.Errorf("encode %s: %w", c.ID, err)
		}
	}
	return nil
}

// credsImportBulk reads JSONL from stdin (produced by creds export) and
// imports each credential into the database.
//
//	cat backup.jsonl | claude-proxy creds import-bulk --db ./proxy.db
func credsImportBulk(ctx context.Context, args []string) {
	fs := flag.NewFlagSet("creds import-bulk", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args)
	db := openDB(*dbPath)
	defer db.Close()
	n, err := importBulk(ctx, db, os.Stdin, os.Stdout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "import-bulk: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("imported %d credential(s)\n", n)
}

// importBulk imports the JSONL exportCreds writes, stopping at the first line
// that fails, and returns how many credentials it imported.
func importBulk(ctx context.Context, db *store.DB, in io.Reader, out io.Writer) (int, error) {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 4<<20), 4<<20)
	n := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var el exportLine
		if err := json.Unmarshal([]byte(line), &el); err != nil {
			return n, fmt.Errorf("parse line %d: %w", n+1, err)
		}
		// Write to a temp file so ingest.Import can read it.
		tmp, err := os.CreateTemp("", "claude-proxy-import-*.json")
		if err != nil {
			return n, fmt.Errorf("temp file: %w", err)
		}
		// Re-encode only the claudeAiOauth wrapper that ingest expects.
		type credFile struct {
			ClaudeAiOauth any `json:"claudeAiOauth"`
		}
		if err := json.NewEncoder(tmp).Encode(credFile{ClaudeAiOauth: el.ClaudeAiOauth}); err != nil {
			tmp.Close()
			_ = os.Remove(tmp.Name())
			return n, fmt.Errorf("write temp: %w", err)
		}
		tmp.Close()

		c, err := ingest.Import(ctx, db, tmp.Name(), el.Label, el.Weight)
		_ = os.Remove(tmp.Name())
		if err != nil {
			return n, fmt.Errorf("import %q: %w", el.Label, err)
		}
		fmt.Fprintf(out, "imported %s  label=%q  sub=%s  weight=%d  expires=%s\n",
			c.ID, c.Label, c.SubscriptionType, c.Weight, c.ExpiresAt.Format(time.RFC3339))
		n++
	}
	if err := scanner.Err(); err != nil {
		return n, fmt.Errorf("read stdin: %w", err)
	}
	return n, nil
}

// credsUsage fetches live usage from Anthropic for each credential (or one).
func credsUsage(ctx context.Context, args []string) {
	fs := flag.NewFlagSet("creds usage", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args)
	db := openDB(*dbPath)
	defer db.Close()

	list, err := creds.List(ctx, db)
	if err != nil {
		fmt.Fprintf(os.Stderr, "list: %v\n", err)
		os.Exit(1)
	}
	if fs.NArg() > 0 {
		id := fs.Arg(0)
		var filtered []*creds.Credential
		for _, c := range list {
			if c.ID == id {
				filtered = append(filtered, c)
			}
		}
		if len(filtered) == 0 {
			fmt.Fprintf(os.Stderr, "no credential with id %q\n", id)
			os.Exit(1)
		}
		list = filtered
	}

	client := &http.Client{Timeout: 10 * time.Second}
	for _, c := range list {
		// usage.Fetch is Anthropic's /api/oauth/usage; other providers have
		// no usage API and would just answer 401 to a foreign token.
		if !provider.Get(c.Provider).PollsUsage {
			fmt.Printf("%s  %s  [%s]\n  (no usage API for provider %s)\n\n", c.ID, c.Label, string(c.Status), c.Provider)
			continue
		}
		u, fetchErr := usage.Fetch(ctx, client, c.AccessToken)
		fmt.Printf("%s  %s  [%s]\n", c.ID, c.Label, string(c.Status))
		if fetchErr != nil {
			fmt.Printf("  error: %s\n", fetchErr.Error())
			continue
		}
		printUsageBucket("  5h     ", &u.FiveHour)
		printUsageBucket("  7d     ", &u.SevenDay)
		if sc := u.ScopedWeekly(); sc != nil {
			printUsageBucket(fmt.Sprintf("  7d %-4.4s", strings.ToLower(sc.Label)),
				&usage.Bucket{Utilization: &sc.Pct, ResetsAt: sc.ResetsAt})
		}
		fmt.Println()
	}
}

func printUsageBucket(label string, b *usage.Bucket) {
	if b == nil || b.Utilization == nil {
		return
	}
	resets := ""
	if b.ResetsAt != nil && *b.ResetsAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, *b.ResetsAt); err == nil {
			resets = "  resets " + t.UTC().Format("2006-01-02 15:04 UTC")
		}
	}
	fmt.Printf("%s  %5.1f%%%s\n", label, *b.Utilization, resets)
}

func runUsers(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "users: missing subcommand (create|list|email|stats|token|disable|enable|rm|refresh|limit|suggestions|subagents)")
		os.Exit(2)
	}
	ctx := context.Background()
	switch args[0] {
	case "create":
		usersCreate(ctx, args[1:])
	case "list":
		usersList(ctx, args[1:])
	case "email":
		if code := usersEmail(ctx, args[1:], os.Stdout, os.Stderr); code != 0 {
			os.Exit(code)
		}
	case "stats":
		usersStats(ctx, args[1:])
	case "token":
		usersToken(ctx, args[1:])
	case "disable":
		usersDisable(ctx, args[1:])
	case "enable":
		usersEnable(ctx, args[1:])
	case "rm":
		usersRm(ctx, args[1:])
	case "refresh":
		usersRefresh(ctx, args[1:])
	case "limit":
		usersLimit(ctx, args[1:])
	case "suggestions":
		usersSuggestions(ctx, args[1:])
	case "subagents":
		if code := usersSubagents(ctx, args[1:], os.Stdout, os.Stderr); code != 0 {
			os.Exit(code)
		}
	default:
		fmt.Fprintf(os.Stderr, "users: unknown subcommand %q\n", args[0])
		os.Exit(2)
	}
}

func usersCreate(ctx context.Context, args []string) {
	fs := flag.NewFlagSet("users create", flag.ExitOnError)
	name := fs.String("name", "", "user name (unique label)")
	email := fs.String("email", "", "member e-mail the token belongs to (optional, unique)")
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args)
	if *name == "" {
		fmt.Fprintln(os.Stderr, "--name is required")
		os.Exit(2)
	}
	db := openDB(*dbPath)
	defer db.Close()
	var (
		ut  *usertoken.UserToken
		err error
	)
	if *email != "" {
		ut, err = usertoken.CreateWithEmail(ctx, db, *name, *email)
	} else {
		ut, err = usertoken.Create(ctx, db, *name)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "create: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("created %s  name=%q  token=%s\n", ut.ID, ut.Name, ut.Token)
}

// usersEmail sets the e-mail a user token belongs to. It refuses an address
// already on another token. Returns the process exit code.
func usersEmail(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) < 2 || strings.HasPrefix(args[0], "-") || strings.HasPrefix(args[1], "-") {
		fmt.Fprintln(stderr, "users email <id> <email> [--db PATH]")
		return 2
	}
	fs := flag.NewFlagSet("users email", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	if err := fs.Parse(args[2:]); err != nil {
		return 2
	}
	db, err := store.Open(*dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "open db %s: %v\n", *dbPath, err)
		return 1
	}
	defer db.Close()
	if err := usertoken.SetEmail(ctx, db, args[0], args[1]); err != nil {
		fmt.Fprintf(stderr, "email: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "%s: e-mail set to %s\n", args[0], usertoken.NormalizeEmail(args[1]))
	return 0
}

func usersList(ctx context.Context, args []string) {
	fs := flag.NewFlagSet("users list", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args)
	db := openDB(*dbPath)
	defer db.Close()
	if err := printUsers(ctx, db, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "list: %v\n", err)
		os.Exit(1)
	}
}

// printUsers writes the users table of `users list`.
func printUsers(ctx context.Context, db *store.DB, w io.Writer) error {
	list, err := usertoken.List(ctx, db)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Fprintln(w, "(no user tokens)")
		return nil
	}
	now := time.Now()
	fmt.Fprintf(w, "%-22s  %-20s  %-28s  %-8s  %-25s  %-25s  %-6s  %-9s  %-16s  %s\n",
		"ID", "NAME", "EMAIL", "STATUS", "CREATED", "LAST_USED", "SUGG", "SUBAGENTS", "LIMIT (OUT TOK)", "USED (OUT TOK)")
	for _, ut := range list {
		lastUsed := "-"
		if ut.LastUsedAt != nil {
			lastUsed = ut.LastUsedAt.Format(time.RFC3339)
		}
		limitCol, usageCol := "none", "-"
		if usertoken.HasLimit(ut.LimitOutputTokens, ut.LimitWindowSeconds) {
			limitCol = fmt.Sprintf("%s/%s",
				usertoken.FormatTokens(ut.LimitOutputTokens),
				usertoken.FormatWindow(time.Duration(ut.LimitWindowSeconds)*time.Second))
			st, err := usertoken.LimitStatus(ctx, db, ut.ID, ut.LimitOutputTokens, ut.LimitWindowSeconds, now)
			if err != nil {
				usageCol = "err"
			} else {
				usageCol = fmt.Sprintf("%s (%.0f%%)", usertoken.FormatTokens(st.UsageOutputTokens), st.UsagePct())
				if st.Blocked {
					usageCol += " BLOCKED until " + st.BlockedUntil.UTC().Format("15:04 UTC")
				}
			}
		}
		// SUGG reads "blocked" when the proxy answers this user's
		// prompt-suggestion requests instead of forwarding them.
		sugg := "fwd"
		if ut.BlockSuggestions {
			sugg = "block"
		}
		// SUBAGENTS reads "spread" when each subagent gets its own binding,
		// "share" when subagents stay on the session's subscription.
		agents := "share"
		if ut.SpreadSubagents {
			agents = "spread"
		}
		email := ut.Email
		if email == "" {
			email = "-"
		}
		fmt.Fprintf(w, "%-22s  %-20s  %-28s  %-8s  %-25s  %-25s  %-6s  %-9s  %-16s  %s\n",
			ut.ID, ut.Name, email, string(ut.Status),
			ut.CreatedAt.Format(time.RFC3339), lastUsed, sugg, agents, limitCol, usageCol)
	}
	return nil
}

// usersLimit sets or clears a user's rolling-window usage limit.
func usersLimit(ctx context.Context, args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "users limit <id> --tokens 1M --window 24h | --none")
		os.Exit(2)
	}
	id := args[0]
	fs := flag.NewFlagSet("users limit", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	lf := addLimitFlags(fs)
	_ = fs.Parse(args[1:])
	limitTokens, windowSecs, err := lf.value()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	db := openDB(*dbPath)
	defer db.Close()
	if err := usertoken.SetLimit(ctx, db, id, limitTokens, windowSecs); err != nil {
		fmt.Fprintf(os.Stderr, "limit: %v\n", err)
		os.Exit(1)
	}
	if limitTokens == 0 {
		fmt.Printf("%s: limit cleared (unlimited)\n", id)
		return
	}
	fmt.Printf("%s: limit set to %s output tokens per %s\n",
		id, usertoken.FormatTokens(limitTokens),
		usertoken.FormatWindow(time.Duration(windowSecs)*time.Second))
}

// limitFlags are the limit arguments of `users limit`, shared with
// CLAUDIO_DEFAULT_LIMIT so both accept exactly the same text.
type limitFlags struct {
	tokens, window *string
	none           *bool
}

func addLimitFlags(fs *flag.FlagSet) limitFlags {
	return limitFlags{
		tokens: fs.String("tokens", "", "limit in output tokens (accepts K/M/G, e.g. 1M)"),
		window: fs.String("window", "", "rolling window: 1h, 6h, 24h, 7d, 30d"),
		none:   fs.Bool("none", false, "clear the limit (unlimited)"),
	}
}

// value validates the parsed flags; --none is 0, 0.
func (f limitFlags) value() (limitTokens, windowSecs int64, err error) {
	switch {
	case *f.none:
		if *f.tokens != "" || *f.window != "" {
			return 0, 0, errors.New("--none cannot be combined with --tokens/--window")
		}
		return 0, 0, nil
	case *f.tokens == "" || *f.window == "":
		return 0, 0, errors.New("both --tokens and --window are required (or --none to clear)")
	}
	u, err := usertoken.ParseTokens(*f.tokens)
	if err != nil {
		return 0, 0, err
	}
	dur, err := usage.ParsePeriod(*f.window)
	if err != nil {
		return 0, 0, err
	}
	if u == 0 {
		return 0, 0, errors.New("--tokens must be greater than 0 (use --none to clear)")
	}
	return u, int64(dur / time.Second), nil
}

// parseDefaultLimit reads CLAUDIO_DEFAULT_LIMIT, the usage limit of members
// created by a claudio browser login: the arguments of `users limit` after
// the id ("--tokens 1M --window 24h" or "--none"). Empty or "0" = unlimited.
func parseDefaultLimit(v string) (limitTokens, windowSecs int64, err error) {
	v = strings.TrimSpace(v)
	if v == "" || v == "0" {
		return 0, 0, nil
	}
	fs := flag.NewFlagSet("CLAUDIO_DEFAULT_LIMIT", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	lf := addLimitFlags(fs)
	if err := fs.Parse(strings.Fields(v)); err != nil {
		return 0, 0, err
	}
	if fs.NArg() > 0 {
		return 0, 0, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	return lf.value()
}

func usersStats(ctx context.Context, args []string) {
	fs := flag.NewFlagSet("users stats", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	period := fs.String("period", "24h", "time window: 1h, 6h, 24h, 7d, 30d")
	_ = fs.Parse(args)

	dur, err := usage.ParsePeriod(*period)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	since := time.Now().Add(-dur).Unix()

	db := openDB(*dbPath)
	defer db.Close()

	// Optional: filter to a single user token (positional arg).
	filterID := ""
	if fs.NArg() > 0 {
		filterID = fs.Arg(0)
	}

	stats, err := usertoken.Stats(ctx, db, time.Unix(since, 0), filterID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "stats: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Period: last %s\n\n", *period)
	fmt.Printf("%-22s  %-20s  %8s  %6s  %6s  %10s  %10s  %9s  %6s\n",
		"ID", "NAME", "REQUESTS", "OK", "ERR", "SENT", "RECEIVED", "AVG_LAT", "CONVS")

	for _, s := range stats {
		avgLat := "-"
		if s.Requests > 0 {
			avgLat = fmt.Sprintf("%dms", s.AvgLatencyMs)
		}
		fmt.Printf("%-22s  %-20s  %8d  %6d  %6d  %10s  %10s  %9s  %6d\n",
			s.ID, s.Name,
			s.Requests, s.OK, s.Errors,
			fmtBytes(s.BytesSent), fmtBytes(s.BytesReceived),
			avgLat, s.Conversations)
	}
	if len(stats) == 0 && filterID != "" {
		fmt.Fprintf(os.Stderr, "no user token with id %q\n", filterID)
		os.Exit(1)
	}
}

func fmtBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1fG", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1fM", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1fK", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%dB", n)
	}
}

func usersToken(ctx context.Context, args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "users token <id>")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("users token", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args[1:])
	db := openDB(*dbPath)
	defer db.Close()
	ut, err := usertoken.Get(ctx, db, args[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "token: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(ut.Token)
}

// usersSubagents turns subagent spreading on or off for a user: on gives each
// Claude Code subagent its own binding, preferring a subscription its session
// is not using; off keeps subagents on the session's subscription.
func usersSubagents(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) < 2 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(stderr, "users subagents <id> on|off [--db PATH]")
		fmt.Fprintln(stderr, "  on  = each subagent gets its own binding, preferring an unused subscription (default)")
		fmt.Fprintln(stderr, "  off = subagents share the session's subscription")
		return 2
	}
	var on bool
	switch strings.ToLower(args[1]) {
	case "on", "spread", "true", "1":
		on = true
	case "off", "share", "false", "0":
	default:
		fmt.Fprintf(stderr, "users subagents: expected on|off, got %q\n", args[1])
		return 2
	}
	fs := flag.NewFlagSet("users subagents", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	if err := fs.Parse(args[2:]); err != nil {
		return 2
	}
	db, err := store.Open(*dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "open db %s: %v\n", *dbPath, err)
		return 1
	}
	defer db.Close()
	if err := usertoken.SetSpreadSubagents(ctx, db, args[0], on); err != nil {
		fmt.Fprintf(stderr, "subagents: %v\n", err)
		return 1
	}
	if on {
		fmt.Fprintln(stdout, "subagents get their own subscriptions for", args[0])
	} else {
		fmt.Fprintln(stdout, "subagents share the session's subscription for", args[0])
	}
	return 0
}

// usersSuggestions toggles whether the proxy answers Claude Code's
// prompt-suggestion requests locally instead of forwarding them upstream.
func usersSuggestions(ctx context.Context, args []string) {
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "users suggestions <id> on|off")
		fmt.Fprintln(os.Stderr, "  on  = answer suggestion requests locally, spending no quota")
		fmt.Fprintln(os.Stderr, "  off = forward them to Anthropic (default)")
		os.Exit(2)
	}
	var block bool
	switch strings.ToLower(args[1]) {
	case "on", "block", "true", "1":
		block = true
	case "off", "allow", "false", "0":
		block = false
	default:
		fmt.Fprintf(os.Stderr, "users suggestions: expected on|off, got %q\n", args[1])
		os.Exit(2)
	}
	fs := flag.NewFlagSet("users suggestions", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args[2:])
	db := openDB(*dbPath)
	defer db.Close()
	if err := usertoken.SetBlockSuggestions(ctx, db, args[0], block); err != nil {
		fmt.Fprintf(os.Stderr, "suggestions: %v\n", err)
		os.Exit(1)
	}
	if block {
		fmt.Println("blocking prompt suggestions for", args[0])
	} else {
		fmt.Println("forwarding prompt suggestions for", args[0])
	}
}

func usersDisable(ctx context.Context, args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "users disable <id>")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("users disable", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args[1:])
	db := openDB(*dbPath)
	defer db.Close()
	if err := usertoken.SetStatus(ctx, db, args[0], usertoken.StatusDisabled); err != nil {
		fmt.Fprintf(os.Stderr, "disable: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("disabled", args[0])
}

func usersEnable(ctx context.Context, args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "users enable <id>")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("users enable", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args[1:])
	db := openDB(*dbPath)
	defer db.Close()
	if err := usertoken.SetStatus(ctx, db, args[0], usertoken.StatusActive); err != nil {
		fmt.Fprintf(os.Stderr, "enable: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("enabled", args[0])
}

func usersRm(ctx context.Context, args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "users rm <id>")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("users rm", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args[1:])
	db := openDB(*dbPath)
	defer db.Close()
	if err := usertoken.Delete(ctx, db, args[0]); err != nil {
		fmt.Fprintf(os.Stderr, "rm: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("removed", args[0])
}

func usersRefresh(ctx context.Context, args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "users refresh <id>")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("users refresh", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	_ = fs.Parse(args[1:])
	db := openDB(*dbPath)
	defer db.Close()
	token, err := usertoken.Refresh(ctx, db, args[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "refresh: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("refreshed %s  token=%s\n", args[0], token)
}

// credsUsageHistory renders terminal charts from stored usage snapshots.
func credsUsageHistory(ctx context.Context, args []string) {
	fs := flag.NewFlagSet("creds usage-history", flag.ExitOnError)
	dbPath := fs.String("db", "./proxy.db", "sqlite database path")
	period := fs.String("period", "24h", "time window: 1h, 6h, 24h, 7d, 30d")
	_ = fs.Parse(args)

	dur, err := usage.ParsePeriod(*period)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	db := openDB(*dbPath)
	defer db.Close()

	since := time.Now().Add(-dur)

	list, err := creds.List(ctx, db)
	if err != nil {
		fmt.Fprintf(os.Stderr, "list: %v\n", err)
		os.Exit(1)
	}

	// Optional: filter to a single credential.
	if fs.NArg() > 0 {
		id := fs.Arg(0)
		var filtered []*creds.Credential
		for _, c := range list {
			if c.ID == id {
				filtered = append(filtered, c)
			}
		}
		if len(filtered) == 0 {
			fmt.Fprintf(os.Stderr, "no credential with id %q\n", id)
			os.Exit(1)
		}
		list = filtered
	}

	for _, c := range list {
		snaps, err := usage.History(ctx, db, c.ID, since)
		if err != nil {
			fmt.Fprintf(os.Stderr, "history %s: %v\n", c.ID, err)
			continue
		}
		fmt.Printf("%s  %s  [%s]\n", c.ID, c.Label, string(c.Status))
		fmt.Println(usage.Chart(snaps, c.Label, *period))
	}
}
