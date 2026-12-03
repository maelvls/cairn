package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	gwTestIss = "https://vls.dev"
	gwTestAud = "https://cairn.example" // the test server's BaseURL
)

// gwIssuer signs workload tokens the way the house's issuer does and writes
// its public key where Cairn reads it.
type gwIssuer struct {
	t    *testing.T
	key  *ecdsa.PrivateKey
	jwks string // the JWKS file
}

func newGWIssuer(t *testing.T) *gwIssuer {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	i := &gwIssuer{t: t, key: k, jwks: filepath.Join(t.TempDir(), "jwks.json")}
	b64 := base64.RawURLEncoding.EncodeToString
	x, y := make([]byte, 32), make([]byte, 32)
	k.X.FillBytes(x)
	k.Y.FillBytes(y)
	raw, _ := json.Marshal(map[string]any{"keys": []any{map[string]string{"kty": "EC", "crv": "P-256", "use": "sig", "alg": "ES256", "kid": "key-1", "x": b64(x), "y": b64(y)}}})
	if err := os.WriteFile(i.jwks, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return i
}

// claims are those of a good token of sub for Cairn, to change at will.
func (i *gwIssuer) claims(sub string) map[string]any {
	now := time.Now()
	return map[string]any{"iss": gwTestIss, "sub": sub, "aud": gwTestAud, "iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(50 * time.Minute).Unix()}
}

func (i *gwIssuer) sign(header, claims map[string]any) string {
	i.t.Helper()
	b64 := base64.RawURLEncoding.EncodeToString
	h, _ := json.Marshal(header)
	c, _ := json.Marshal(claims)
	signed := b64(h) + "." + b64(c)
	sum := sha256.Sum256([]byte(signed))
	r, s, err := ecdsa.Sign(rand.Reader, i.key, sum[:])
	if err != nil {
		i.t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signed + "." + b64(sig)
}

func (i *gwIssuer) token(claims map[string]any) string {
	return i.sign(map[string]any{"alg": "ES256", "typ": "JWT", "kid": "key-1"}, claims)
}

// What a call of the gateway must show, and what is refused: the email in
// a header is believed only from the gateway itself, on the machine.
func TestGatewayCaller(t *testing.T) {
	iss := newGWIssuer(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	trust := newGatewayTrust(iss.jwks, gwTestIss, gwTestAud+"/", "docker:accueil", log)
	good := iss.token(iss.claims("docker:accueil"))
	with := func(c map[string]any, k string, v any) map[string]any { c[k] = v; return c }
	tampered := good[:len(good)-4] + "AAAA"
	otherKey := newGWIssuer(t)
	me := http.Header{headerGatewayEmail: {"me@example.com"}}

	for _, c := range []struct {
		name, token string
		header      http.Header
		wantErr     string // "" lets the call through
	}{
		{"the gateway", good, http.Header{headerGatewayEmail: {"Me@Example.com "}, headerGatewayClient: {"Claude"}}, ""},
		{"no client name", good, me, ""},
		{"nobody's name", good, http.Header{}, "in someone's name"},
		{"through the reverse proxy", good, http.Header{headerGatewayEmail: {"me@example.com"}, "X-Forwarded-For": {"203.0.113.7"}}, "not through the reverse proxy"},
		{"another service", iss.token(iss.claims("docker:foncia")), me, "isn't the gateway"},
		{"a token for Anthropic", iss.token(with(iss.claims("docker:accueil"), "aud", "https://api.anthropic.com")), me, "made for"},
		{"a token for another service", iss.token(with(iss.claims("docker:accueil"), "aud", "https://aspi.example")), me, "made for"},
		{"aud as a list", iss.token(with(iss.claims("docker:accueil"), "aud", []string{"https://aspi.example", gwTestAud})), me, ""},
		{"another issuer", iss.token(with(iss.claims("docker:accueil"), "iss", "https://evil.example.com")), me, "iss"},
		{"expired", iss.token(with(iss.claims("docker:accueil"), "exp", time.Now().Add(-time.Minute).Unix())), me, "expired"},
		{"no exp", iss.token(with(iss.claims("docker:accueil"), "exp", 0)), me, "no exp"},
		{"not valid yet", iss.token(with(iss.claims("docker:accueil"), "nbf", time.Now().Add(time.Hour).Unix())), me, "not valid yet"},
		{"a changed signature", tampered, me, "bad signature"},
		{"signed by someone else", otherKey.token(otherKey.claims("docker:accueil")), me, "bad signature"},
		{"an unknown kid", iss.sign(map[string]any{"alg": "ES256", "kid": "key-2"}, iss.claims("docker:accueil")), me, "isn't the issuer's"},
		{"alg none", iss.sign(map[string]any{"alg": "none", "kid": "key-1"}, iss.claims("docker:accueil")), me, "not ES256"},
		{"alg HS256", iss.sign(map[string]any{"alg": "HS256", "kid": "key-1"}, iss.claims("docker:accueil")), me, "not ES256"},
		{"not a JWT", "a.b.c", me, "not a JWT"},
	} {
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		r.Header = c.header
		call, err := trust.caller(r, c.token)
		switch {
		case c.wantErr == "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.wantErr == "":
			if call.email != "me@example.com" || call.client != c.header.Get(headerGatewayClient) || call.sub != "docker:accueil" {
				t.Errorf("%s: %+v", c.name, call)
			}
		case err == nil:
			t.Errorf("%s: let through as %+v", c.name, call)
		case !strings.Contains(err.Error(), c.wantErr):
			t.Errorf("%s: refused with %q, want %q in it", c.name, err, c.wantErr)
		}
	}

	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set(headerGatewayEmail, "me@example.com")
	r.Header.Set(headerGatewayClient, strings.Repeat("é", 150))
	if call, err := trust.caller(r, good); err != nil || len([]rune(call.client)) != 100 {
		t.Errorf("a long client name is cut at 100 runes: %v %d", err, len([]rune(call.client)))
	}

	if newGatewayTrust("", gwTestIss, gwTestAud, "docker:accueil", log) != nil ||
		newGatewayTrust(iss.jwks, gwTestIss, gwTestAud, " , ", log) != nil ||
		newGatewayTrust(iss.jwks, "", gwTestAud, "docker:accueil", log) != nil {
		t.Error("a gateway without the issuer's keys, its name, or anyone to trust")
	}
}

// gatewayServer is a test server trusting iss's tokens for docker:accueil.
func gatewayServer(t *testing.T, iss *gwIssuer) (*Server, *httptest.Server) {
	return testServerWith(t, func(c *Config) {
		c.BaseURL = gwTestAud
		c.GatewayJWKS = iss.jwks
		c.GatewayIssuer = gwTestIss
		c.GatewaySubjects = "docker:accueil"
	})
}

// gwPost sends a JSON-RPC tools/list to path as the gateway would.
func gwPost(t *testing.T, base, path, token, email string, forwarded bool) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base+path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if email != "" {
		req.Header.Set(headerGatewayEmail, email)
		req.Header.Set(headerGatewayClient, "Grok")
	}
	if forwarded {
		req.Header.Set("X-Forwarded-For", "203.0.113.7")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// /mcp with the gateway's token: the request runs as the Cairn account of
// the email the gateway gives, and only for an existing, enabled account.
func TestGatewayOnMCP(t *testing.T) {
	iss := newGWIssuer(t)
	s, ts := gatewayServer(t, iss)
	good := iss.token(iss.claims("docker:accueil"))

	bob, err := s.store.CreateUser("bob@example.com", "Bob", false)
	if err != nil {
		t.Fatal(err)
	}
	carol, err := s.store.CreateUser("carol@example.com", "Carol", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.SetUserDisabled(carol.ID, true); err != nil {
		t.Fatal(err)
	}

	// Whose identity the tools get: requireMCPAuth in front of a handler
	// that says who the user is.
	whoami := s.requireMCPAuth(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, requestUser(r).ID)
	})
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("Authorization", "Bearer "+good)
	r.Header.Set(headerGatewayEmail, "Bob@Example.com")
	w := httptest.NewRecorder()
	whoami(w, r)
	if w.Code != http.StatusOK || w.Body.String() != bob.ID {
		t.Errorf("the gateway for bob: %d %q, want bob's id", w.Code, w.Body.String())
	}

	for _, c := range []struct {
		name, token, email string
		forwarded          bool
		want               int
		wantBody           string
	}{
		{"the gateway for an account", good, "bob@example.com", false, http.StatusOK, `"tools"`},
		{"an email without an account", good, "stranger@example.com", false, http.StatusForbidden, "no Cairn account for stranger@example.com"},
		{"a disabled account", good, "carol@example.com", false, http.StatusForbidden, "disabled"},
		{"nobody's name", good, "", false, http.StatusUnauthorized, "in someone's name"},
		{"from the Internet", good, "bob@example.com", true, http.StatusUnauthorized, "reverse proxy"},
		{"another service's token", iss.token(iss.claims("docker:foncia")), "bob@example.com", false, http.StatusUnauthorized, "isn't the gateway"},
		{"a token for another service", iss.token(func() map[string]any { c := iss.claims("docker:accueil"); c["aud"] = "https://aspi.example"; return c }()), "bob@example.com", false, http.StatusUnauthorized, "made for"},
		{"alg none", iss.sign(map[string]any{"alg": "none", "kid": "key-1"}, iss.claims("docker:accueil")), "bob@example.com", false, http.StatusUnauthorized, "not ES256"},
	} {
		code, body := gwPost(t, ts.URL, "/mcp", c.token, c.email, c.forwarded)
		if code != c.want || !strings.Contains(body, c.wantBody) {
			t.Errorf("%s: %d %s, want %d with %q", c.name, code, body, c.want, c.wantBody)
		}
	}

	// The gateway's token opens /mcp only, not the rest of the API.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/artifacts", nil)
	req.Header.Set("Authorization", "Bearer "+good)
	req.Header.Set(headerGatewayEmail, "bob@example.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("the gateway's token on /api: %d", resp.StatusCode)
	}

	// Cairn's own tokens still work on /mcp, gateway or not.
	admin := login(t, ts.URL, "admin@example.com", "admin-password")
	if isGatewayToken(admin.token) || !isGatewayToken(good) {
		t.Error("Cairn's own JWTs and the gateway's are told apart by their header")
	}
	if code, body := gwPost(t, ts.URL, "/mcp", admin.token, "", false); code != http.StatusOK || !strings.Contains(body, `"tools"`) {
		t.Errorf("Cairn's own token on /mcp: %d %s", code, body)
	}
	// Even with the gateway's headers: a Cairn token is the user's own.
	if code, _ := gwPost(t, ts.URL, "/mcp", admin.token, "bob@example.com", true); code != http.StatusOK {
		t.Errorf("Cairn's own token with gateway headers: %d", code)
	}
}

// Without a gateway, its token is just an invalid token.
func TestGatewayOff(t *testing.T) {
	iss := newGWIssuer(t)
	_, ts := testServerWith(t, func(c *Config) { c.BaseURL = gwTestAud })
	code, body := gwPost(t, ts.URL, "/mcp", iss.token(iss.claims("docker:accueil")), "admin@example.com", false)
	if code != http.StatusUnauthorized || strings.Contains(body, "gateway") {
		t.Errorf("a workload token without a gateway: %d %s", code, body)
	}

	if _, err := New(Config{DataDir: t.TempDir(), AdminEmail: "a@example.com", GatewayJWKS: iss.jwks, GatewayIssuer: gwTestIss, GatewaySubjects: "docker:accueil"}); err == nil {
		t.Error("a gateway without --base-url starts")
	}
	if _, err := New(Config{DataDir: t.TempDir(), AdminEmail: "a@example.com", BaseURL: gwTestAud, GatewayJWKS: iss.jwks, GatewayIssuer: gwTestIss}); err == nil {
		t.Error("a gateway without subjects starts")
	}
}
