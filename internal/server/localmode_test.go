package server

import (
	"net/http"
	"strings"
	"testing"
)

func TestValidateLocalMode(t *testing.T) {
	for addr, ok := range map[string]bool{
		"127.0.0.1:8787": true,
		"[::1]:8787":     true,
		"localhost:8787": true,
		":8787":          false,
		"0.0.0.0:8787":   false,
		"10.0.0.5:8787":  false,
		"cairn.local:1":  false,
	} {
		err := validateLocalMode(Config{Addr: addr, LocalUser: "admin@example.com"})
		if (err == nil) != ok {
			t.Errorf("%s: err = %v, want ok=%v", addr, err, ok)
		}
	}
	if err := validateLocalMode(Config{Addr: ":8787"}); err != nil {
		t.Errorf("local mode off: %v", err)
	}
}

func localServer(t *testing.T) string {
	_, ts := testServerWith(t, func(c *Config) {
		c.Addr = "127.0.0.1:8787"
		c.BaseURL = "http://cairn.local:8787"
		c.LocalUser = "admin@example.com"
	})
	return ts.URL
}

func localReq(t *testing.T, method, url string, hdr map[string]string) int {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(`{"name":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		if k == "Host" {
			req.Host = v
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestLocalModeActsAsLocalUser(t *testing.T) {
	base := localServer(t)
	for _, token := range []string{"", "expired-or-garbage"} {
		c := &testClient{t: t, base: base, token: token}
		var me struct {
			Email string `json:"email"`
		}
		c.mustDo("GET", "/api/me", nil, &me, http.StatusOK)
		if me.Email != "admin@example.com" {
			t.Errorf("token %q: me = %q", token, me.Email)
		}
	}
	// A same-origin browser write and a CLI write (no Origin) go through.
	if got := localReq(t, "POST", base+"/api/artifacts", map[string]string{"Sec-Fetch-Site": "same-origin"}); got != http.StatusCreated {
		t.Errorf("same-origin create: %d", got)
	}
	if got := localReq(t, "POST", base+"/api/artifacts", nil); got != http.StatusCreated {
		t.Errorf("CLI create: %d", got)
	}
	if got := localReq(t, "GET", base+"/api/me", map[string]string{"Host": "cairn.local:8787"}); got != http.StatusOK {
		t.Errorf("base-url host: %d", got)
	}
}

func TestLocalModeRefusesBrowserAttacks(t *testing.T) {
	base := localServer(t)
	// DNS rebinding: a foreign host name pointing at 127.0.0.1.
	if got := localReq(t, "GET", base+"/api/artifacts", map[string]string{"Host": "evil.example:8787"}); got != http.StatusMisdirectedRequest {
		t.Errorf("rebinding: %d", got)
	}
	// Cross-site writes, the wildcard-CORS MCP endpoint included.
	cross := map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}
	for _, path := range []string{"/api/artifacts", "/mcp"} {
		if got := localReq(t, "POST", base+path, cross); got != http.StatusForbidden {
			t.Errorf("cross-site POST %s: %d", path, got)
		}
	}
}

// Another site must not frame the pages that act as the local user (the
// admin page's buttons, say): CrossOriginProtection lets cross-site GETs
// through, framing included.
func TestLocalModeRefusesFraming(t *testing.T) {
	base := localServer(t)
	for _, path := range []string{"/admin", "/", "/api/me", "/no-such-page"} {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if csp := resp.Header.Get("Content-Security-Policy"); csp != "frame-ancestors 'self'" {
			t.Errorf("GET %s: CSP = %q", path, csp)
		}
		if xfo := resp.Header.Get("X-Frame-Options"); xfo != "SAMEORIGIN" {
			t.Errorf("GET %s: X-Frame-Options = %q", path, xfo)
		}
	}
}

func TestLocalModeOffStillNeedsAuth(t *testing.T) {
	_, ts := testServer(t)
	c := &testClient{t: t, base: ts.URL}
	c.mustDo("GET", "/api/me", nil, nil, http.StatusUnauthorized)
}

func TestLocalModeUnknownUser(t *testing.T) {
	cfg := Config{
		DataDir:       t.TempDir(),
		Addr:          "127.0.0.1:8787",
		AdminEmail:    "admin@example.com",
		AdminPassword: "x",
		LocalUser:     "nobody@example.com",
	}
	if _, err := New(cfg); err == nil {
		t.Fatal("want an error for a local user that does not exist")
	}
}
