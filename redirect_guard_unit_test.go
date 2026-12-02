package blockrun

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// redirectStep builds the (req, via) pair net/http hands CheckRedirect for a
// single hop from origURL to toURL answered with status.
func redirectStep(t *testing.T, method, origURL, toURL string, status int, header http.Header) (*http.Request, []*http.Request) {
	t.Helper()
	orig, err := http.NewRequest(method, origURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		orig.Header[k] = v
	}
	next := method
	if method != http.MethodGet && method != http.MethodHead {
		switch status {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther:
			next = http.MethodGet
		}
	}
	req, err := http.NewRequest(next, toURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header = orig.Header.Clone()
	req.Response = &http.Response{StatusCode: status, Request: orig}
	return req, []*http.Request{orig}
}

func TestCheckCredentialedRedirectRules(t *testing.T) {
	paid := http.Header{"Payment-Signature": {"sig"}}
	xpay := http.Header{"X-Payment": {"sig"}}
	key := http.Header{"Authorization": {"Bearer brk_live_x"}}

	cases := []struct {
		name    string
		method  string
		from    string
		to      string
		status  int
		header  http.Header
		refused bool
	}{
		{"unpaid POST may leave the origin", http.MethodPost, "https://blockrun.ai/api/v1/x", "https://other.example/x", 307, nil, false},
		{"unpaid POST may be turned into a GET", http.MethodPost, "https://blockrun.ai/api/v1/x", "https://blockrun.ai/api/v1/y", 302, nil, false},
		{"paid POST, same-origin 308", http.MethodPost, "https://blockrun.ai/api/v1/x", "https://blockrun.ai/api/v1/x/", 308, paid, false},
		{"paid POST, same-origin 307", http.MethodPost, "https://blockrun.ai/api/v1/x", "https://blockrun.ai/api/v1/x/", 307, paid, false},
		{"default port is the same origin", http.MethodPost, "https://blockrun.ai/api/v1/x", "https://blockrun.ai:443/api/v1/x/", 308, paid, false},
		{"host case is the same origin", http.MethodPost, "https://blockrun.ai/api/v1/x", "https://BlockRun.AI/api/v1/x/", 308, paid, false},
		{"paid GET, same-origin 302", http.MethodGet, "https://blockrun.ai/api/v1/pm", "https://blockrun.ai/api/v1/pm/", 302, paid, false},
		{"paid POST, cross-origin 307", http.MethodPost, "https://blockrun.ai/api/v1/x", "https://attacker.example/x", 307, paid, true},
		{"paid POST, subdomain", http.MethodPost, "https://blockrun.ai/api/v1/x", "https://evil.blockrun.ai/x", 308, paid, true},
		{"paid POST, https to http", http.MethodPost, "https://blockrun.ai/api/v1/x", "http://blockrun.ai/api/v1/x", 308, paid, true},
		{"paid POST, other port", http.MethodPost, "https://blockrun.ai/api/v1/x", "https://blockrun.ai:8443/api/v1/x", 307, paid, true},
		{"paid GET, cross-origin 302", http.MethodGet, "https://blockrun.ai/api/v1/pm", "https://attacker.example/pm", 302, paid, true},
		{"paid POST, same-origin 301", http.MethodPost, "https://blockrun.ai/api/v1/x", "https://blockrun.ai/api/v1/y", 301, paid, true},
		{"paid POST, same-origin 302", http.MethodPost, "https://blockrun.ai/api/v1/x", "https://blockrun.ai/api/v1/y", 302, paid, true},
		{"paid POST, same-origin 303", http.MethodPost, "https://blockrun.ai/api/v1/x", "https://blockrun.ai/api/v1/y", 303, paid, true},
		{"X-PAYMENT, cross-origin", http.MethodPost, "https://blockrun.ai/api/v1/x", "https://attacker.example/x", 307, xpay, true},
		{"API key, cross-origin", http.MethodPost, "https://api.blockrun.ai/v1/x", "https://attacker.example/x", 307, key, true},
		{"API key, same-origin 308", http.MethodPost, "https://api.blockrun.ai/v1/x", "https://api.blockrun.ai/v1/x/", 308, key, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, via := redirectStep(t, tc.method, tc.from, tc.to, tc.status, tc.header)
			err := checkCredentialedRedirect(req, via)
			var refused *RedirectRefusedError
			if got := errors.As(err, &refused); got != tc.refused {
				t.Fatalf("refused = %v (err %v), want %v", got, err, tc.refused)
			}
			if tc.refused && (refused.StatusCode != tc.status || refused.Method != tc.method) {
				t.Errorf("refusal = %+v, want status %d method %s", refused, tc.status, tc.method)
			}
		})
	}
}

// TestCheckCredentialedRedirectJudgesEveryHopAgainstTheFirst: a same-origin
// hop followed by a cross-origin one is refused at the second hop, because
// the origin that counts is the request the SDK built.
func TestCheckCredentialedRedirectJudgesEveryHopAgainstTheFirst(t *testing.T) {
	req1, via := redirectStep(t, http.MethodPost, "https://blockrun.ai/api/v1/x", "https://blockrun.ai/api/v1/x/", 308, http.Header{"Payment-Signature": {"sig"}})
	if err := checkCredentialedRedirect(req1, via); err != nil {
		t.Fatalf("first hop: %v", err)
	}
	next, _ := url.Parse("https://attacker.example/x")
	req2 := req1.Clone(req1.Context())
	req2.URL = next
	req2.Response = &http.Response{StatusCode: 307, Request: req1}
	if err := checkCredentialedRedirect(req2, append(via, req1)); err == nil {
		t.Fatal("second hop to another origin was allowed")
	}
}

func TestRedirectRefusedErrorRedactsPasswords(t *testing.T) {
	req, via := redirectStep(t, http.MethodPost, "https://blockrun.ai/api/v1/x", "https://u:secret@attacker.example/x", 307, http.Header{"Payment-Signature": {"sig"}})
	err := checkCredentialedRedirect(req, via)
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("err = %v, want a refusal with the password redacted", err)
	}
}

// TestGuardRedirectsKeepsTheDefaultLimit: replacing CheckRedirect drops
// net/http's 10-redirect limit unless it is restated.
func TestGuardRedirectsKeepsTheDefaultLimit(t *testing.T) {
	check := guardRedirects(nil)
	req, _ := http.NewRequest(http.MethodGet, "https://blockrun.ai/x", nil)
	via := make([]*http.Request, maxRedirects)
	for i := range via {
		via[i] = req
	}
	if err := check(req, via[:maxRedirects-1]); err != nil {
		t.Fatalf("redirect %d refused: %v", maxRedirects-1, err)
	}
	if err := check(req, via); err == nil {
		t.Fatalf("redirect %d allowed, want net/http's default limit", maxRedirects)
	}
}

// TestEveryConstructorInstallsTheGuard covers the clients built without a
// user-supplied http.Client: Base, Solana and the API-key rail.
func TestEveryConstructorInstallsTheGuard(t *testing.T) {
	base, err := NewLLMClient(testPrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	sol, err := NewLLMClientSolana(testSolanaKey(t), "http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	key, err := NewLLMClient("brk_live_guardtest")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]*LLMClient{"base": base, "solana": sol, "api key": key} {
		if c.httpClient.CheckRedirect == nil {
			t.Fatalf("%s: http.Client has no CheckRedirect", name)
		}
		req, via := redirectStep(t, http.MethodPost, "https://blockrun.ai/x", "https://attacker.example/x", 307, http.Header{"Payment-Signature": {"sig"}})
		var refused *RedirectRefusedError
		if !errors.As(c.httpClient.CheckRedirect(req, via), &refused) {
			t.Errorf("%s: cross-origin paid redirect was not refused", name)
		}
	}
}

// TestSetHTTPClientNilKeepsTheGuardedDefault: a nil client used to be stored
// and panic on the first request.
func TestSetHTTPClientNilKeepsTheGuardedDefault(t *testing.T) {
	c, err := NewLLMClient(testPrivateKey, WithHTTPClient(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.httpClient == nil || c.httpClient.CheckRedirect == nil {
		t.Fatal("WithHTTPClient(nil) left no guarded client")
	}
}

// A poll-ownership proof is valid for minutes and collects the wallet's media
// job, so a proof-only poll must not follow a redirect off the origin either.
func TestPollProofHeadersAreTreatedAsCredentials(t *testing.T) {
	proof := http.Header{
		"X-Poll-Wallet":    {"wallet"},
		"X-Poll-Timestamp": {"1700000000"},
		"X-Poll-Signature": {"sig"},
	}
	req, via := redirectStep(t, http.MethodGet, "https://sol.blockrun.ai/api/v1/videos/generations/j", "https://other.example/j", http.StatusFound, proof)
	err := checkCredentialedRedirect(req, via)
	var refused *RedirectRefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("proof-only poll followed a cross-origin redirect: err=%v", err)
	}
	req, via = redirectStep(t, http.MethodGet, "https://sol.blockrun.ai/api/v1/videos/generations/j", "https://sol.blockrun.ai/api/v1/videos/generations/j/", http.StatusPermanentRedirect, proof)
	if err := checkCredentialedRedirect(req, via); err != nil {
		t.Fatalf("same-origin redirect of a proof poll was refused: %v", err)
	}
}
