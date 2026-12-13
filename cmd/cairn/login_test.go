package main

import "testing"

func TestNormalizeHost(t *testing.T) {
	for in, want := range map[string]string{
		"cairn.vls.dev":          "https://cairn.vls.dev",
		"cairn.vls.dev/":         "https://cairn.vls.dev",
		"https://cairn.vls.dev/": "https://cairn.vls.dev",
		"http://10.0.0.2:8787":   "http://10.0.0.2:8787",
		"localhost:8787":         "http://localhost:8787",
		"127.0.0.1:8787":         "http://127.0.0.1:8787",
		"[::1]:8787":             "http://[::1]:8787",
		"example.com:8443":       "https://example.com:8443",
	} {
		if got := normalizeHost(in); got != want {
			t.Errorf("normalizeHost(%q) = %q, want %q", in, got, want)
		}
	}
}
