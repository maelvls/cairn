package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/aloisdeniel/cairn/internal/server"
)

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", envOr("CAIRN_ADDR", ":8787"), "listen address")
	dataDir := fs.String("data-dir", envOr("CAIRN_DATA_DIR", "data"), "data directory")
	baseURL := fs.String("base-url", envOr("CAIRN_BASE_URL", ""), "external base URL (https enables Secure cookies)")
	tokenTTL := fs.Duration("token-ttl", envDurationOr("CAIRN_TOKEN_TTL", 7*24*time.Hour), "JWT lifetime")
	adminEmail := fs.String("admin-email", envOr("CAIRN_ADMIN_EMAIL", ""), "bootstrap admin email (first run only)")
	adminPassword := fs.String("admin-password", envOr("CAIRN_ADMIN_PASSWORD", ""), "optional bootstrap admin password (omit to choose it in the browser at first sign-in)")
	maxUploadMB := fs.Int64("max-upload-mb", envInt64Or("CAIRN_MAX_UPLOAD_MB", 256), "max decompressed upload size (MiB)")
	queryTimeout := fs.Duration("query-timeout", envDurationOr("CAIRN_QUERY_TIMEOUT", 10*time.Second), "shared database query timeout")
	googleClientID := fs.String("google-client-id", envOr("CAIRN_GOOGLE_CLIENT_ID", ""), "Google OAuth client id: replaces email/password sign-in with Google (needs --base-url)")
	googleClientSecret := fs.String("google-client-secret", envOr("CAIRN_GOOGLE_CLIENT_SECRET", ""), "Google OAuth client secret")
	mcpURL := fs.String("mcp-url", envOr("CAIRN_MCP_URL", ""), "external URL of the MCP endpoint when a proxy serves it elsewhere (default <base-url>/mcp); OAuth tokens are bound to it")
	gatewayJWKS := fs.String("gateway-jwks", envOr("CAIRN_GATEWAY_JWKS", ""), "JWKS file of the issuer of a gateway's workload tokens: lets that gateway of MCP connectors call /mcp in a user's name (empty = off; needs --base-url, the tokens' audience)")
	gatewayIssuer := fs.String("gateway-issuer", envOr("CAIRN_GATEWAY_ISSUER", "https://vls.dev"), "iss of the gateway's workload tokens")
	gatewaySubjects := fs.String("gateway-subjects", envOr("CAIRN_GATEWAY_SUBJECTS", "docker:accueil"), "comma-separated sub(s) of the gateway's workload tokens")
	ntfyURL := fs.String("ntfy-url", envOr("CAIRN_NTFY_URL", "https://ntfy.sh"), "ntfy server for comment notifications; users pick their topic in the gallery")
	ntfyToken := fs.String("ntfy-token", envOr("CAIRN_NTFY_TOKEN", ""), "ntfy access token, for a self-hosted ntfy with access control (prefer the env var)")
	maxQueryRows := fs.Int("max-query-rows", int(envInt64Or("CAIRN_MAX_QUERY_ROWS", 10000)), "max rows returned per query")
	anthropicAPIKey := fs.String("anthropic-api-key", envOr("CAIRN_ANTHROPIC_API_KEY", ""), "Anthropic API key: enables cairn.ai (artifacts calling Claude) for signed-in users")
	aiModel := fs.String("ai-model", envOr("CAIRN_AI_MODEL", ""), "default Claude model for cairn.ai (default claude-sonnet-5-5)")
	aiDailyLimit := fs.Int("ai-daily-limit", int(envInt64Or("CAIRN_AI_DAILY_LIMIT", 200)), "cairn.ai requests per user per UTC day (0 = unlimited)")
	localUser := fs.String("local-user", envOr("CAIRN_LOCAL_USER", ""), "turn sign-in off: requests without valid credentials act as this user's email (single-user server; needs a loopback --addr such as 127.0.0.1:8787)")
	aiMaxTokens := fs.Int("ai-max-tokens", int(envInt64Or("CAIRN_AI_MAX_TOKENS", 4096)), "max_tokens cap per cairn.ai request")
	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	srv, err := server.New(server.Config{
		Addr:          *addr,
		DataDir:       *dataDir,
		BaseURL:       *baseURL,
		TokenTTL:      *tokenTTL,
		AdminEmail:    *adminEmail,
		AdminPassword: *adminPassword,
		MaxUploadMB:   *maxUploadMB,
		QueryTimeout:  *queryTimeout,
		MaxQueryRows:  *maxQueryRows,
		Logger:        logger,

		GoogleClientID:     *googleClientID,
		GoogleClientSecret: *googleClientSecret,
		MCPURL:             *mcpURL,
		GatewayJWKS:        *gatewayJWKS,
		GatewayIssuer:      *gatewayIssuer,
		GatewaySubjects:    *gatewaySubjects,
		NtfyURL:            *ntfyURL,
		NtfyToken:          *ntfyToken,

		AnthropicAPIKey: *anthropicAPIKey,
		// Undocumented: point cairn.ai at a proxy or a fake (e2e tests).
		AnthropicBaseURL: os.Getenv("CAIRN_ANTHROPIC_BASE_URL"),
		AIModel:          *aiModel,
		AIDailyLimit:     *aiDailyLimit,
		AIMaxTokens:      *aiMaxTokens,
		LocalUser:        *localUser,
	})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return srv.Run(ctx)
}

func envDurationOr(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func envInt64Or(key string, def int64) int64 {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}
