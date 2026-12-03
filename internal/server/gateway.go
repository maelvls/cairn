package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aloisdeniel/cairn/internal/store"
)

// Gateway trust: a reverse proxy of MCP connectors (one connector for several
// services, such as the gateway of https://vls.dev/mcp) calls POST /mcp in the
// name of a user, without a Cairn token. It shows two things:
//
//   - who it is: its Authorization header is a workload token, a short ES256
//     JWT signed by an issuer this server trusts (GatewayIssuer), naming the
//     gateway (sub in GatewaySubjects) and made for this server (aud =
//     BaseURL). It is checked locally against the issuer's public keys, a
//     JWKS file (GatewayJWKS);
//   - in whose name: X-Gateway-User-Email is the account that approved the
//     assistant at the gateway, X-Gateway-Client the assistant's name. Only
//     believed with the gateway's token, and only for an existing, enabled
//     Cairn account with that email, the way Google sign-in finds accounts:
//     the gateway never creates one nor gives more than Cairn's own login.
//
// Requests that came through the reverse proxy in front of Cairn (they carry
// X-Forwarded-For) are refused: the gateway calls from the machine, so that
// a leaked token alone is not enough from the Internet.
//
// Off unless GatewayJWKS is set. Cairn's own tokens, API keys and OAuth
// access tokens work as before.

// The headers in which the gateway says in whose name it calls.
const (
	headerGatewayEmail  = "X-Gateway-User-Email"
	headerGatewayClient = "X-Gateway-Client"
)

// gatewayTrust checks the gateway's calls. nil: no gateway.
type gatewayTrust struct {
	jwks     string   // the issuer's public keys, a JWKS file
	issuer   string   // e.g. https://vls.dev
	audience string   // this server: BaseURL, e.g. https://cairn.vls.dev
	subjects []string // who the gateway is, e.g. docker:accueil
	log      *slog.Logger
	now      func() time.Time

	mu   sync.Mutex
	keys map[string]*ecdsa.PublicKey // by kid
	read time.Time                   // last read of the JWKS file
}

// newGatewayTrust returns nil without the issuer's keys, its name or anyone
// to trust: no gateway.
func newGatewayTrust(jwks, issuer, audience, subjects string, log *slog.Logger) *gatewayTrust {
	g := &gatewayTrust{jwks: jwks, issuer: issuer, audience: strings.TrimRight(audience, "/"), log: log, now: time.Now}
	for _, s := range strings.Split(subjects, ",") {
		if s = strings.TrimSpace(s); s != "" {
			g.subjects = append(g.subjects, s)
		}
	}
	if jwks == "" || issuer == "" || len(g.subjects) == 0 {
		return nil
	}
	return g
}

// isGatewayToken tells a workload token from Cairn's own JWTs, which are
// JWTs too (two dots): Cairn's header is always alg HS256 without a kid.
// Anything else that looks like a JWT goes to the gateway check, which
// refuses every algorithm but ES256.
func isGatewayToken(token string) bool {
	head, _, ok := strings.Cut(token, ".")
	if !ok || strings.Count(token, ".") != 2 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(head)
	if err != nil {
		return false
	}
	var h struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if json.Unmarshal(raw, &h) != nil {
		return false
	}
	return h.Alg != "HS256" || h.Kid != ""
}

// gatewayCall is a call of the gateway that passed the checks.
type gatewayCall struct {
	sub    string // the gateway, e.g. docker:accueil
	email  string // lower-cased, trimmed
	client string // the assistant's name, at most 100 runes
}

// caller checks a call of the gateway: its token, where it came from, and
// in whose name it is.
func (g *gatewayTrust) caller(r *http.Request, token string) (*gatewayCall, error) {
	if r.Header.Get("X-Forwarded-For") != "" {
		return nil, errors.New("the gateway calls from the machine, not through the reverse proxy")
	}
	sub, err := g.verify(token)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(g.subjects, sub) {
		return nil, fmt.Errorf("%s isn't the gateway", sub)
	}
	email := strings.ToLower(strings.TrimSpace(r.Header.Get(headerGatewayEmail)))
	if email == "" {
		return nil, errors.New("no " + headerGatewayEmail + ": the gateway calls in someone's name")
	}
	client := strings.TrimSpace(r.Header.Get(headerGatewayClient))
	if rs := []rune(client); len(rs) > 100 {
		client = string(rs[:100])
	}
	return &gatewayCall{sub: sub, email: email, client: client}, nil
}

// gatewayUser resolves a call of the gateway to the Cairn user it is made
// for. The error is the reason for the refusal, with its HTTP status: the
// caller is on the machine, and a refusal without a reason is the hard one
// to fix.
func (s *Server) gatewayUser(r *http.Request, token string) (*store.User, int, error) {
	c, err := s.gateway.caller(r, token)
	if err != nil {
		return nil, http.StatusUnauthorized, err
	}
	u, err := s.store.UserByEmail(c.email)
	if errors.Is(err, store.ErrNotFound) {
		return nil, http.StatusForbidden, fmt.Errorf("no Cairn account for %s", c.email)
	}
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("looking up %s: %w", c.email, err)
	}
	if u.Disabled {
		return nil, http.StatusForbidden, fmt.Errorf("the Cairn account of %s is disabled", c.email)
	}
	s.log.Info("gateway call", "gateway", c.sub, "email", u.Email, "client", c.client, "path", r.URL.Path)
	return u, 0, nil
}

// maxWorkloadToken is well above any workload token (about 350 bytes).
const maxWorkloadToken = 4096

// clockLeeway is how far in the future a token may start: the issuer is on
// the same machine, whose clock NTP may still step.
const clockLeeway = 30 * time.Second

// verify checks a workload token and returns its sub: signed (ES256) by the
// issuer, with its iss, not expired, and made for this server.
func (g *gatewayTrust) verify(token string) (string, error) {
	if len(token) > maxWorkloadToken {
		return "", errors.New("the token is too long")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("not a JWT")
	}
	hb, err1 := base64.RawURLEncoding.DecodeString(parts[0])
	cb, err2 := base64.RawURLEncoding.DecodeString(parts[1])
	sig, err3 := base64.RawURLEncoding.DecodeString(parts[2])
	if errors.Join(err1, err2, err3) != nil {
		return "", errors.New("not a JWT")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if json.Unmarshal(hb, &header) != nil {
		return "", errors.New("not a JWT")
	}
	// The issuer's only algorithm: "none" and the symmetric ones, which
	// would take the public key for a secret, never get further.
	if header.Alg != "ES256" {
		return "", fmt.Errorf("alg %q, not ES256", header.Alg)
	}
	key := g.key(header.Kid)
	if key == nil {
		return "", fmt.Errorf("signed with a key (kid %q) that isn't the issuer's", header.Kid)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(key, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return "", errors.New("bad signature")
	}

	var claims struct {
		Iss string      `json:"iss"`
		Sub string      `json:"sub"`
		Aud jwtAudience `json:"aud"`
		Exp float64     `json:"exp"`
		Nbf float64     `json:"nbf"`
	}
	if json.Unmarshal(cb, &claims) != nil {
		return "", errors.New("claims that can't be read")
	}
	now, exp := g.now(), time.Unix(int64(claims.Exp), 0)
	switch {
	case claims.Iss != g.issuer:
		return "", fmt.Errorf("iss %q, not %s", claims.Iss, g.issuer)
	case !slices.Contains(claims.Aud, g.audience):
		return "", fmt.Errorf("made for %q, not for %s", strings.Join(claims.Aud, ", "), g.audience)
	case claims.Exp == 0:
		return "", errors.New("no exp")
	case !now.Before(exp):
		return "", fmt.Errorf("expired %s ago", now.Sub(exp).Round(time.Second))
	case now.Add(clockLeeway).Before(time.Unix(int64(claims.Nbf), 0)):
		return "", errors.New("not valid yet")
	case claims.Sub == "":
		return "", errors.New("no sub")
	}
	return claims.Sub, nil
}

// jwtAudience is a JWT's aud: a string, or a list of them.
type jwtAudience []string

func (a *jwtAudience) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*a = jwtAudience{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*a = many
	return nil
}

// key returns the issuer's key with that kid. The file is read at the first
// token and again when a kid is unknown (the issuer rotated its key), at
// most every 5 seconds so that tokens signed by anyone can't make the file
// be read in a loop.
func (g *gatewayTrust) key(kid string) *ecdsa.PublicKey {
	g.mu.Lock()
	defer g.mu.Unlock()
	if k := g.keys[kid]; k != nil {
		return k
	}
	if now := g.now(); g.read.IsZero() || now.Sub(g.read) > 5*time.Second {
		g.read = now
		keys, err := readJWKS(g.jwks)
		if err != nil {
			g.log.Warn("gateway: reading the issuer's public keys", "err", err)
			return nil
		}
		g.keys = keys
	}
	return g.keys[kid]
}

// readJWKS reads the P-256 keys of a JWKS file, by kid.
func readJWKS(path string) (map[string]*ecdsa.PublicKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Crv string `json:"crv"`
			Kid string `json:"kid"`
			X   string `json:"x"`
			Y   string `json:"y"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(raw, &set); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	keys := map[string]*ecdsa.PublicKey{}
	for _, k := range set.Keys {
		x, errx := base64.RawURLEncoding.DecodeString(k.X)
		y, erry := base64.RawURLEncoding.DecodeString(k.Y)
		if k.Kty != "EC" || k.Crv != "P-256" || k.Kid == "" || errx != nil || erry != nil || len(x) != 32 || len(y) != 32 {
			continue
		}
		// Refuses a point that isn't on the curve.
		pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), slices.Concat([]byte{4}, x, y))
		if err != nil {
			continue
		}
		keys[k.Kid] = pub
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("%s: no ES256 key in it", path)
	}
	return keys, nil
}
