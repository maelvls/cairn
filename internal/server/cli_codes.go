package server

import (
	"crypto/rand"
	"crypto/subtle"
	"net/http"
	"strings"
	"sync"
	"time"
)

// CLI sign-in codes: when the CLI runs on another machine than the browser
// (SSH, a terminal app on a phone), /auth/cli shows a short code instead of
// handing the token to 127.0.0.1. The CLI trades the code, with the state
// only it and the sign-in URL know, for the token. Codes live in memory:
// short-lived, single use, and dropped after a few wrong tries.

const (
	cliCodeTTL      = 10 * time.Minute
	cliCodeAttempts = 5
	// No 0/O, 1/I/L: easy to read and type on a phone.
	cliCodeAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"
)

type cliCode struct {
	code    string // normalized, without the dash
	token   string
	expires time.Time
	tries   int
}

type cliCodes struct {
	mu      sync.Mutex
	byState map[string]*cliCode
}

// issue stores a token for state and returns its code, as "ABCD-EFGH".
func (cc *cliCodes) issue(state, token string) (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = cliCodeAlphabet[int(b[i])%len(cliCodeAlphabet)]
	}
	cc.mu.Lock()
	defer cc.mu.Unlock()
	if cc.byState == nil {
		cc.byState = map[string]*cliCode{}
	}
	now := time.Now()
	for st, c := range cc.byState {
		if now.After(c.expires) {
			delete(cc.byState, st)
		}
	}
	cc.byState[state] = &cliCode{code: string(b), token: token, expires: now.Add(cliCodeTTL)}
	return string(b[:4]) + "-" + string(b[4:]), nil
}

// redeem returns the token for state and code, once.
func (cc *cliCodes) redeem(state, code string) (string, bool) {
	code = strings.Map(func(r rune) rune {
		switch {
		case r == '-' || r == ' ':
			return -1
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		}
		return r
	}, code)
	cc.mu.Lock()
	defer cc.mu.Unlock()
	c := cc.byState[state]
	if c == nil {
		return "", false
	}
	if time.Now().After(c.expires) {
		delete(cc.byState, state)
		return "", false
	}
	if subtle.ConstantTimeCompare([]byte(c.code), []byte(code)) != 1 {
		if c.tries++; c.tries >= cliCodeAttempts {
			delete(cc.byState, state)
		}
		return "", false
	}
	delete(cc.byState, state)
	return c.token, true
}

// handleCLICode trades a sign-in code shown by /auth/cli for its token.
func (s *Server) handleCLICode(w http.ResponseWriter, r *http.Request) {
	var in struct {
		State string `json:"state"`
		Code  string `json:"code"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	token, ok := s.cliCodes.redeem(in.State, in.Code)
	if !ok {
		writeError(w, http.StatusUnauthorized, "wrong or expired code")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": token})
}
