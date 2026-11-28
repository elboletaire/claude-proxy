// Package webui serves the management/monitoring dashboard (cookie-authenticated
// REST API under /api/ + embedded SPA) at the root "/". It is mounted by the
// serve command only when a UI password or single sign-on is configured. Legacy /ui* paths
// permanently redirect to the root.
package webui

import (
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/p4u/claude-proxy/internal/claudeoauth"
	"github.com/p4u/claude-proxy/internal/codexgateway"
	"github.com/p4u/claude-proxy/internal/creds"
	"github.com/p4u/claude-proxy/internal/store"
)

//go:embed all:static
var staticFS embed.FS

// Server holds the dependencies and auth state for the web UI.
type Server struct {
	db            *store.DB
	refresher     *creds.Refresher
	password      string
	secureCookies bool
	// sso, when set, replaces the password: sign-in goes through the OpenID
	// Connect provider and the password routes answer 404.
	sso *SSO

	hmacKey []byte
	static  fs.FS
	limiter *loginLimiter
	codex   *codexgateway.Client
	// claudeLogin holds in-flight Anthropic browser sign-ins.
	claudeLogin *claudeoauth.Flow
	// logins is the claudio API's pending device logins, approved on
	// /claudio/login; nil turns the page off.
	logins LoginApprover
	// defaultLimit is given to members created at their first claudio login.
	defaultLimit MemberLimit

	codexOAuthMu   sync.Mutex
	codexOAuthLast time.Time

	// resets holds the rate-limit reset routes' cache, locks and idempotency keys.
	resets *limitResets
}

// New builds the web UI HTTP handler. It authenticates itself via a signed
// session cookie keyed by the password and a secret persisted in the database,
// so sessions survive restarts and end when the password changes.
func New(db *store.DB, refresher *creds.Refresher, password string, secureCookies bool) http.Handler {
	return NewWithCodex(db, refresher, password, secureCookies, nil)
}

// NewWithCodex builds the UI with optional access to a private CLIProxyAPI
// sidecar. New remains for tests and deployments that do not enable Codex.
func NewWithCodex(db *store.DB, refresher *creds.Refresher, password string, secureCookies bool, codex *codexgateway.Client) http.Handler {
	return NewWithOptions(db, refresher, Options{Password: password, SecureCookies: secureCookies, Codex: codex})
}

// Options configures NewWithOptions.
type Options struct {
	// Password is the shared UI password. Ignored when SSO is set.
	Password string
	// SSO switches sign-in to single sign-on (see NewSSO); nil keeps the
	// password login.
	SSO           *SSO
	SecureCookies bool
	Codex         *codexgateway.Client
	// Logins enables the claudio approval page (/claudio/login); it needs
	// SSO. Nil leaves the page a 404.
	Logins LoginApprover
	// DefaultLimit is the usage limit of members created by a claudio login.
	DefaultLimit MemberLimit
}

// NewWithOptions builds the web UI handler.
func NewWithOptions(db *store.DB, refresher *creds.Refresher, opts Options) http.Handler {
	password, secureCookies, codex := opts.Password, opts.SecureCookies, opts.Codex
	if opts.SSO != nil {
		// No password may open a session alongside SSO, not even an empty one.
		password = ""
	}
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		// The embed directive guarantees the directory exists; this cannot fail
		// at runtime, but fall back to the raw FS to stay safe.
		sub = staticFS
	}
	return &Server{
		db:            db,
		refresher:     refresher,
		password:      password,
		secureCookies: secureCookies,
		sso:           opts.SSO,
		hmacKey:       deriveKey(password, sessionSecret(db)),
		static:        sub,
		limiter:       newLoginLimiter(),
		codex:         codex,
		claudeLogin:   claudeoauth.New(),
		logins:        opts.Logins,
		defaultLimit:  opts.DefaultLimit,
		resets:        newLimitResets(),
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case path == "/ui" || strings.HasPrefix(path, "/ui/"):
		// Legacy /ui* paths permanently redirect to the root, stripping the
		// /ui prefix but preserving the remainder and query string.
		target := strings.TrimPrefix(path, "/ui")
		if target == "" {
			target = "/"
		}
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusPermanentRedirect)
	case s.sso != nil && strings.HasPrefix(path, "/auth/"):
		// GET /auth/login, GET /auth/callback, POST /auth/logout.
		s.sso.auth.Routes().ServeHTTP(w, r)
	case path == claudioLoginPath:
		s.serveClaudioLogin(w, r)
	case path == "/api" || strings.HasPrefix(path, "/api/"):
		s.serveAPI(w, r, strings.TrimPrefix(path, "/api"))
	default:
		s.serveStatic(w, r)
	}
}

// serveAPI dispatches the REST API. `rest` is the path after /api (e.g.
// "/login", "/stats/requests"). Unauthenticated endpoints are handled first;
// everything else requires a valid session cookie.
func (s *Server) serveAPI(w http.ResponseWriter, r *http.Request, rest string) {
	w.Header().Set("Content-Type", "application/json")

	if s.sso != nil {
		switch rest {
		case "/session":
			s.handleSSOSession(w, r)
			return
		case "/login", "/logout":
			// Sign-in and sign-out live under /auth/; there is no password.
			writeErr(w, http.StatusNotFound, "not found")
			return
		}
		if !s.ssoAuthorize(w, r) {
			return
		}
		s.serveAuthenticatedAPI(w, r, rest)
		return
	}

	switch rest {
	case "/login":
		s.handleLogin(w, r)
		return
	case "/logout":
		s.handleLogout(w, r)
		return
	case "/session":
		s.handleSession(w, r)
		return
	}

	if !s.authenticated(r) {
		writeErr(w, http.StatusUnauthorized, "authentication required")
		return
	}
	s.serveAuthenticatedAPI(w, r, rest)
}

// serveAPI's routes past the authentication check, shared by both sign-in
// methods.
func (s *Server) serveAuthenticatedAPI(w http.ResponseWriter, r *http.Request, rest string) {
	switch {
	case rest == "/overview" && r.Method == http.MethodGet:
		s.handleOverview(w, r)
	case rest == "/stats/requests" && r.Method == http.MethodGet:
		s.handleStatsSeries(w, r, "requests")
	case rest == "/stats/tokens" && r.Method == http.MethodGet:
		s.handleStatsSeries(w, r, "tokens")
	case rest == "/stats/users" && r.Method == http.MethodGet:
		s.handleStatsUsers(w, r)
	case rest == "/stats/latency" && r.Method == http.MethodGet:
		s.handleStatsLatency(w, r)
	case rest == "/stats/totals" && r.Method == http.MethodGet:
		s.handleStatsTotals(w, r)
	case rest == "/stats/selection" && r.Method == http.MethodGet:
		s.handleStatsSelection(w, r)
	case rest == "/stats/subscriptions" && r.Method == http.MethodGet:
		s.handleSubscriptionValue(w, r)
	case rest == "/usage/current" && r.Method == http.MethodGet:
		s.handleUsageCurrent(w, r)
	case rest == "/usage/history" && r.Method == http.MethodGet:
		s.handleUsageHistory(w, r)
	case rest == "/routing/events" && r.Method == http.MethodGet:
		s.handleRoutingEvents(w, r)
	case rest == "/conversations" && r.Method == http.MethodGet:
		s.handleConversations(w, r)
	case strings.HasPrefix(rest, "/conversations/"):
		s.handleConversationSub(w, r, strings.TrimPrefix(rest, "/conversations/"))
	case rest == "/credentials" || strings.HasPrefix(rest, "/credentials/"):
		s.handleCredentials(w, r, strings.TrimPrefix(rest, "/credentials"))
	case rest == "/codex" || strings.HasPrefix(rest, "/codex/"):
		s.handleSidecar(w, r, codexgateway.CodexChannel, strings.TrimPrefix(rest, "/codex"))
	case rest == "/gemini" || strings.HasPrefix(rest, "/gemini/"):
		s.handleSidecar(w, r, codexgateway.GeminiChannel, strings.TrimPrefix(rest, "/gemini"))
	case rest == "/users" || strings.HasPrefix(rest, "/users/"):
		s.handleUsers(w, r, strings.TrimPrefix(rest, "/users"))
	case rest == "/plugins" || strings.HasPrefix(rest, "/plugins/"):
		s.handlePlugins(w, r, strings.TrimPrefix(rest, "/plugins"))
	default:
		writeErr(w, http.StatusNotFound, "not found")
	}
}

// serveStatic serves embedded assets from the root, with SPA fallback: any
// non-file path (deep link like /dashboard, or a directory) returns index.html
// so client-side hash routing works on hard refresh.
func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/")
	if rel == "" {
		s.serveFile(w, r, "index.html")
		return
	}

	f, err := s.static.Open(rel)
	if err != nil {
		// SPA fallback.
		s.serveFile(w, r, "index.html")
		return
	}
	st, serr := f.Stat()
	f.Close()
	if serr != nil || st.IsDir() {
		// Directories aren't files → fall back to the SPA entrypoint.
		s.serveFile(w, r, "index.html")
		return
	}
	s.serveFile(w, r, rel)
}

func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, name string) {
	f, err := s.static.Open(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}
	rs, ok := f.(interface {
		Read([]byte) (int, error)
		Seek(int64, int) (int64, error)
	})
	if !ok {
		http.NotFound(w, r)
		return
	}
	http.ServeContent(w, r, name, st.ModTime(), rs)
}

func writeJSON(w http.ResponseWriter, v any) {
	enc := json.NewEncoder(w)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
