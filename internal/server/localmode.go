package server

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/aloisdeniel/cairn/internal/store"
)

// Local mode (Config.LocalUser): a single-user server on a loopback address
// with no sign-in. Every request without valid credentials acts as the local
// user. Binding to loopback keeps other machines out; localGuard keeps out
// the web pages open in the user's browser, which can reach 127.0.0.1 too:
//
//   - DNS rebinding: a hostile domain re-resolved to 127.0.0.1 would be
//     same-origin with the server, so only loopback host names and the
//     --base-url host are served.
//   - Cross-site requests: without a session cookie to withhold, SameSite
//     no longer protects writes, so cross-origin unsafe requests (POST /mcp
//     included, despite its wildcard CORS) are refused.
//   - Clickjacking: cross-site GETs pass, so another site could frame the
//     admin page and have the user click its buttons; in every mode, only
//     the server's own pages may frame its responses (sameOriginFrames).

// validateLocalMode refuses local mode on an address reachable from other
// machines.
func validateLocalMode(cfg Config) error {
	if cfg.LocalUser == "" {
		return nil
	}
	if cfg.GoogleClientID != "" {
		return errors.New("--local-user and Google sign-in are mutually exclusive")
	}
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return fmt.Errorf("--local-user: listen address %q: %w", cfg.Addr, err)
	}
	if !isLoopbackHost(host) {
		return fmt.Errorf("--local-user disables sign-in, so it needs a loopback listen address such as 127.0.0.1:8787 (got %q)", cfg.Addr)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// localUser is the account requests act as in local mode; nil otherwise.
func (s *Server) localUser() (*store.User, error) {
	if s.cfg.LocalUser == "" {
		return nil, nil
	}
	u, err := s.store.UserByEmail(s.cfg.LocalUser)
	if err != nil {
		return nil, fmt.Errorf("local user %s: %w", s.cfg.LocalUser, err)
	}
	if u.Disabled {
		return nil, fmt.Errorf("local user %s is disabled", s.cfg.LocalUser)
	}
	return u, nil
}

// checkLocalUser fails at startup when the local user does not exist.
func (s *Server) checkLocalUser() error {
	_, err := s.localUser()
	return err
}

// localGuard wraps the handler in local mode (see the top of this file).
func (s *Server) localGuard(next http.Handler) http.Handler {
	if s.cfg.LocalUser == "" {
		return next
	}
	allowed := map[string]bool{"localhost": true}
	if u, err := url.Parse(s.cfg.BaseURL); err == nil && u.Hostname() != "" {
		allowed[strings.ToLower(u.Hostname())] = true
	}
	cop := http.NewCrossOriginProtection()
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusForbidden, "cross-origin request refused (local mode)")
	}))
	guarded := cop.Handler(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.ToLower(strings.Trim(host, "[]"))
		if !allowed[host] && !isLoopbackHost(host) {
			writeError(w, http.StatusMisdirectedRequest, "unknown host (local mode)")
			return
		}
		guarded.ServeHTTP(w, r)
	})
}
