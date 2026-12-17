// Package server implements the Cairn HTTP server: APIs, artifact serving and
// the admin UI.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/aloisdeniel/cairn/internal/auth"
	"github.com/aloisdeniel/cairn/internal/store"
	"github.com/aloisdeniel/cairn/internal/versiondb"
)

// Config carries everything `cairn serve` resolves from flags and CAIRN_* env
// vars (flags win).
type Config struct {
	Addr          string
	DataDir       string
	BaseURL       string // external base URL; its scheme drives the Secure cookie flag
	TokenTTL      time.Duration
	AdminEmail    string // bootstrap admin, used only when the user table is empty
	AdminPassword string
	MaxUploadMB   int64 // decompressed size cap per uploaded version
	QueryTimeout  time.Duration
	MaxQueryRows  int
	Logger        *slog.Logger

	// Google OAuth client. When set, Google sign-in replaces email/password
	// and BaseURL is required to build the redirect URI.
	GoogleClientID     string
	GoogleClientSecret string

	// MCPURL is the external URL MCP clients use for POST /mcp, which can be
	// on another host when a reverse proxy forwards it (default:
	// BaseURL/mcp). OAuth access tokens are bound to it.
	MCPURL string

	// Gateway trust (gateway.go): a gateway of MCP connectors may call
	// POST /mcp in a user's name with a workload token. GatewayJWKS is the
	// path of the issuer's public keys (empty: off); the token must come
	// from GatewayIssuer, name one of GatewaySubjects (comma-separated) and
	// be made for BaseURL.
	GatewayJWKS     string
	GatewayIssuer   string
	GatewaySubjects string

	// NtfyURL is the ntfy server comment notifications are published to
	// (default https://ntfy.sh); each user picks their own topic.
	NtfyURL string
	// NtfyToken, when set, is sent as a bearer token: a self-hosted ntfy
	// with access control.
	NtfyToken string

	// AI runtime (cairn.ai in cairn.js, ai.go). Without an Anthropic API key
	// POST /api/artifacts/{id}/ai answers 503.
	AnthropicAPIKey  string
	AnthropicBaseURL string // default https://api.anthropic.com (tests, proxies)
	AIModel          string // default model, the latest Sonnet
	AIDailyLimit     int    // requests per user per UTC day; <= 0 = unlimited
	AIMaxTokens      int    // max_tokens cap (and default) per request

	// LocalUser, when set, turns sign-in off: requests without valid
	// credentials act as this user (localmode.go). Needs a loopback Addr.
	LocalUser string
}

func (c *Config) applyDefaults() {
	if c.Addr == "" {
		c.Addr = ":8787"
	}
	if c.DataDir == "" {
		c.DataDir = "data"
	}
	if c.TokenTTL == 0 {
		c.TokenTTL = 7 * 24 * time.Hour
	}
	if c.MaxUploadMB == 0 {
		c.MaxUploadMB = 256
	}
	if c.QueryTimeout == 0 {
		c.QueryTimeout = 10 * time.Second
	}
	if c.MaxQueryRows == 0 {
		c.MaxQueryRows = 10_000
	}
	if c.NtfyURL == "" {
		c.NtfyURL = "https://ntfy.sh"
	}
	if c.AdminEmail == "" {
		c.AdminEmail = c.LocalUser
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.AnthropicBaseURL == "" {
		c.AnthropicBaseURL = anthropicBaseURL
	}
	if c.AIModel == "" {
		c.AIModel = defaultAIModel
	}
	if c.AIMaxTokens <= 0 {
		c.AIMaxTokens = 4096
	}
}

// Server is the assembled application.
type Server struct {
	cfg    Config
	log    *slog.Logger
	store  *store.Store
	layout store.Layout
	secret []byte
	dbs    *versiondb.Manager
	mux    *http.ServeMux
	secure bool // serve behind https (from BaseURL)

	cliCodes cliCodes // CLI sign-in codes (cli_codes.go)

	// Google endpoints and HTTP client, overridable by tests.
	googleAuthURL  string
	googleTokenURL string
	httpClient     *http.Client

	notifyWG sync.WaitGroup // background comment notifications (notify.go)

	// bus fans out server-side events (today: new comments) to long-lived
	// listeners: the SSE endpoint (handlers_comments_stream.go) and the MCP
	// events deliverer (webhooks.go).
	bus      *EventBus
	presence *presence // agents watching artifacts (presence.go)
	webhooks *webhookDeliverer
	// eventsHeartbeat is how often an events/stream says it is alive.
	eventsHeartbeat time.Duration

	// Anthropic Messages endpoint (overridable by tests), its client and the
	// per-user daily quota.
	anthropicURL string
	aiClient     *http.Client
	ai           aiQuota

	// gateway checks the calls of a gateway of MCP connectors; nil when
	// not configured (gateway.go).
	gateway *gatewayTrust

	tmpl     *template.Template
	tmplOnce sync.Once

	search *searchIndex // text of the artifacts (handlers_search.go)

	// oldCairnJS caches bundlesOldCairnJS by content dir (immutable).
	oldCairnJS sync.Map
}

func New(cfg Config) (*Server, error) {
	cfg.applyDefaults()
	if cfg.GoogleClientID != "" && (cfg.GoogleClientSecret == "" || cfg.BaseURL == "") {
		return nil, errors.New("Google sign-in needs the client secret and --base-url (the redirect URI is <base-url>/auth/google/callback)")
	}
	if err := validateLocalMode(cfg); err != nil {
		return nil, err
	}
	gateway := newGatewayTrust(cfg.GatewayJWKS, cfg.GatewayIssuer, cfg.BaseURL, cfg.GatewaySubjects, cfg.Logger)
	if cfg.GatewayJWKS != "" && (cfg.BaseURL == "" || gateway == nil) {
		return nil, errors.New("gateway trust needs --base-url (the audience of the gateway's tokens), --gateway-issuer and --gateway-subjects")
	}
	layout, err := store.NewLayout(cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("data dir: %w", err)
	}
	st, err := store.Open(layout.MetaDB())
	if err != nil {
		return nil, fmt.Errorf("metadata db: %w", err)
	}
	secret, err := auth.LoadOrCreateSecret(layout.SecretFile())
	if err != nil {
		st.Close()
		return nil, fmt.Errorf("signing secret: %w", err)
	}
	s := &Server{
		cfg:    cfg,
		log:    cfg.Logger,
		store:  st,
		layout: layout,
		secret: secret,
		dbs:    versiondb.NewManager(layout, cfg.QueryTimeout, cfg.MaxQueryRows),
		mux:    http.NewServeMux(),

		googleAuthURL:  googleAuthURL,
		googleTokenURL: googleTokenURL,
		httpClient:     &http.Client{Timeout: 15 * time.Second},

		anthropicURL: strings.TrimRight(cfg.AnthropicBaseURL, "/") + "/v1/messages",
		aiClient:     &http.Client{}, // per-call deadline: aiCallTimeout
	}
	s.gateway = gateway
	s.bus = NewEventBus()
	s.search = newSearchIndex()
	s.presence = newPresence()
	s.webhooks = newWebhookDeliverer(s)
	s.eventsHeartbeat = mcpEventsHeartbeat
	// Fan DB writes out through the event bus: the SSE handler and the MCP
	// deliverer pick them up from there. Hook payload is just the versionId
	// — subscribers re-run their own query to see what changed, so the bus
	// stays cheap and read/write authorization lives on the regular API.
	// via says who wrote (handlers_db.go puts it in the context): the
	// browser, or an agent with the CLI or over MCP.
	s.dbs.SetWriteHook(func(ctx context.Context, artifactID, versionID string) {
		s.search.dataChanged(versionID)
		via, _ := ctx.Value(viaCtxKey).(string)
		data, _ := json.Marshal(map[string]string{
			"artifactId": artifactID,
			"versionId":  versionID,
			"via":        via,
		})
		e := Event{Name: "db.write", ArtifactID: artifactID, Data: data}
		s.presence.observe(e, via)
		s.bus.Publish(e, artifactTopic(artifactID), allEventsTopic)
	})
	if u, err := url.Parse(cfg.BaseURL); err == nil && u.Scheme == "https" {
		s.secure = true
	}
	if err := s.bootstrapAdmin(); err != nil {
		st.Close()
		return nil, err
	}
	if err := s.checkLocalUser(); err != nil {
		st.Close()
		return nil, err
	}
	s.routes()
	s.webhooks.start()
	return s, nil
}

// bootstrapAdmin creates the first admin account when the user table is
// empty. The server refuses to start without one: everything else requires an
// authenticated admin. The account is created unclaimed — the admin chooses
// the password in the browser at first sign-in — unless a bootstrap password
// is explicitly provided (tests, automation).
func (s *Server) bootstrapAdmin() error {
	n, err := s.store.CountUsers()
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	if s.cfg.AdminEmail == "" {
		return errors.New("no users exist yet: provide --admin-email (or CAIRN_ADMIN_EMAIL) to create the first admin; its password is chosen in the browser at first sign-in")
	}
	u, err := s.store.CreateUser(s.cfg.AdminEmail, adminNameFromEmail(s.cfg.AdminEmail), true)
	if err != nil {
		return fmt.Errorf("create bootstrap admin: %w", err)
	}
	if s.cfg.AdminPassword == "" {
		s.log.Info("created bootstrap admin; sign in to choose its password", "email", u.Email)
		return nil
	}
	hash, err := auth.HashPassword(s.cfg.AdminPassword)
	if err != nil {
		return err
	}
	if err := s.store.SetPassword(u.ID, hash, false); err != nil {
		return err
	}
	s.log.Info("created bootstrap admin", "email", u.Email)
	return nil
}

func adminNameFromEmail(email string) string {
	name, _, _ := strings.Cut(email, "@")
	return name
}

func (s *Server) Handler() http.Handler {
	return sameOriginFrames(s.localGuard(s.refreshSession(s.mux)))
}

// Run serves until ctx is cancelled, then shuts down gracefully.
func (s *Server) Run(ctx context.Context) error {
	srv := &http.Server{
		Addr:              s.cfg.Addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		s.log.Info("cairn listening", "addr", s.cfg.Addr, "data", s.cfg.DataDir, "localUser", s.cfg.LocalUser)
		errCh <- srv.ListenAndServe()
	}()
	warmed := make(chan struct{})
	go func() {
		defer close(warmed)
		s.warmSearch(ctx)
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	s.log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := srv.Shutdown(shutdownCtx)
	if err == nil {
		// No handler left to start one: let deliveries in flight end
		// (within notifyTimeout).
		s.notifyWG.Wait()
	}
	<-warmed // it stops with ctx
	s.webhooks.stop()
	s.dbs.Close()
	s.store.Close()
	return err
}
