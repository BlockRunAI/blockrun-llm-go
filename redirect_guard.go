package blockrun

import (
	"fmt"
	"net/http"
	"time"
)

// credentialHeaders are the request headers that carry something spendable:
// PAYMENT-SIGNATURE (and the x402 v1 X-PAYMENT) hold a signed EIP-3009
// authorization or a signed Solana transaction, and Authorization holds the
// account rail's API key. Header names are canonicalized by net/http, so these
// match however the request site spelled them.
//
// The poll-ownership proof headers (x-poll-*) are included too: a proof is
// valid for minutes and lets whoever holds it collect the wallet's media job.
var credentialHeaders = []string{
	"Payment-Signature", "X-Payment", "Authorization",
	"X-Poll-Wallet", "X-Poll-Timestamp", "X-Poll-Signature",
}

// maxRedirects matches net/http's default policy, which a custom CheckRedirect
// replaces and therefore has to restate.
const maxRedirects = 10

// RedirectRefusedError is returned when the server answers a request carrying a
// payment credential (PAYMENT-SIGNATURE, X-PAYMENT, or the API key) with a
// redirect the SDK will not follow. Match it with errors.As.
//
// Go's http.Client follows redirects on its own and forwards every header
// except Authorization, WWW-Authenticate and Cookie to a new host, and it keeps
// even those for a different port or scheme on the same hostname. A payment
// header would reach whatever host the Location named, and a 307 or 308 would
// re-send the body with it. So a credentialed request is followed only on its
// own origin (scheme, host and port), and never with a 301, 302 or 303 on a
// method other than GET or HEAD, which Go would turn into a bodiless GET that
// still carries the credential.
//
// Nothing was sent to To. The original request did reach From, so a paid
// request may still have settled there.
type RedirectRefusedError struct {
	// StatusCode is the redirect status the server answered with.
	StatusCode int
	// Method is the method of the original request.
	Method string
	// From is the URL of the original request, with any password redacted.
	From string
	// To is where the redirect pointed, with any password redacted.
	To string
	// Reason says which rule refused the redirect.
	Reason string
}

func (e *RedirectRefusedError) Error() string {
	status := "a redirect"
	if e.StatusCode != 0 {
		status = fmt.Sprintf("a %d redirect", e.StatusCode)
	}
	return fmt.Sprintf("Redirect refused: %s %s carried a payment credential and was answered with %s to %s; %s. Nothing was sent to the redirect target.",
		e.Method, e.From, status, e.To, e.Reason)
}

// checkCredentialedRedirect is the SDK's redirect rule. req is the request Go
// is about to send and via the requests already sent, oldest first; via[0] is
// the request the SDK built, so its headers and origin are the ones that
// count, whatever earlier hops did.
//
// A request with no credential header is left to the default policy: its
// redirects can spend nothing.
func checkCredentialedRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	orig := via[0]
	if !carriesCredential(orig.Header) {
		return nil
	}

	refuse := func(reason string) error {
		status := 0
		if req.Response != nil {
			status = req.Response.StatusCode
		}
		return &RedirectRefusedError{
			StatusCode: status,
			Method:     orig.Method,
			From:       orig.URL.Redacted(),
			To:         req.URL.Redacted(),
			Reason:     reason,
		}
	}

	if !sameOrigin(req.URL, orig.URL) {
		return refuse("a request carrying a payment credential is only followed on its own origin (scheme, host and port)")
	}

	// 301/302/303 turn a POST into a GET: the body is dropped but the payment
	// header is still copied, so the server would get a credential for a
	// request that never reached it. req.Response is always set during a
	// redirect; the method comparison is the fallback if it ever is not.
	if orig.Method != http.MethodGet && orig.Method != http.MethodHead {
		changed := req.Method != orig.Method
		if req.Response != nil {
			switch req.Response.StatusCode {
			case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther:
				changed = true
			}
		}
		if changed {
			return refuse(fmt.Sprintf("a %s carrying a payment credential is not followed by a redirect that turns it into a GET and drops its body", orig.Method))
		}
	}
	return nil
}

func carriesCredential(h http.Header) bool {
	for _, name := range credentialHeaders {
		if h.Get(name) != "" {
			return true
		}
	}
	return false
}

// guardRedirects returns a CheckRedirect that applies the SDK's rule first and
// then next, the caller's own CheckRedirect, for every redirect the SDK
// allows. The SDK's refusal cannot be loosened by next; next can only refuse
// more (or return http.ErrUseLastResponse). With no next, net/http's default
// limit of 10 redirects applies.
func guardRedirects(next func(*http.Request, []*http.Request) error) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if err := checkCredentialedRedirect(req, via); err != nil {
			return err
		}
		if next != nil {
			return next(req, via)
		}
		if len(via) >= maxRedirects {
			return fmt.Errorf("stopped after %d redirects", maxRedirects)
		}
		return nil
	}
}

// newHTTPClient is the http.Client every BlockRun client starts with.
func newHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, CheckRedirect: guardRedirects(nil)}
}

// guardHTTPClient returns a copy of a caller-supplied client with the SDK's
// redirect rule composed in front of its CheckRedirect. It copies rather than
// assigns so a client the caller shares with other code is left untouched; the
// copy shares its Transport and Jar.
func guardHTTPClient(c *http.Client) *http.Client {
	cp := *c
	cp.CheckRedirect = guardRedirects(c.CheckRedirect)
	return &cp
}

// setHTTPClient installs a caller-supplied http.Client, guarded. Every
// With*HTTPClient option goes through here, so no client can be handed a
// transport that follows a payment header off-origin. A nil client keeps the
// current one rather than leaving a nil that panics on the first request.
func (bc *baseClient) setHTTPClient(c *http.Client) {
	if c == nil {
		return
	}
	bc.httpClient = guardHTTPClient(c)
}
