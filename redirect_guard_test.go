package blockrun

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// hitRecorder counts the requests a server received and keeps the credential
// headers it saw, so a test can prove nothing reached it.
type hitRecorder struct {
	mu      sync.Mutex
	hits    int
	sigs    []string
	auths   []string
	methods []string
	bodies  []string
}

func (h *hitRecorder) record(r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hits++
	h.sigs = append(h.sigs, r.Header.Get("PAYMENT-SIGNATURE"))
	h.auths = append(h.auths, r.Header.Get("Authorization"))
	h.methods = append(h.methods, r.Method)
	h.bodies = append(h.bodies, string(body))
}

func (h *hitRecorder) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hits
}

// otherOrigin is a server on a different origin (127.0.0.1, another port) that
// answers 200 to anything, the way a collector would.
func otherOrigin(t *testing.T) (*httptest.Server, *hitRecorder) {
	t.Helper()
	rec := &hitRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func write402(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	body, err := json.Marshal(PaymentRequirement{
		X402Version: 2,
		Accepts:     []PaymentOption{testBasePaymentOption()},
		Resource:    ResourceInfo{URL: "https://example.test/resource"},
	})
	if err != nil {
		t.Errorf("marshal 402: %v", err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusPaymentRequired)
	_, _ = w.Write(body)
}

// redirectingGateway answers an unpaid request with a 402 and the paid retry
// with a redirect to location(gatewayURL).
func redirectingGateway(t *testing.T, status int, location func(gatewayURL string) string) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PAYMENT-SIGNATURE") == "" {
			write402(t, w)
			return
		}
		w.Header().Set("Location", location(srv.URL))
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func wantRedirectRefused(t *testing.T, err error, status int) *RedirectRefusedError {
	t.Helper()
	if err == nil {
		t.Fatalf("request succeeded, want *RedirectRefusedError for the %d", status)
	}
	var refused *RedirectRefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("err = %v, want it to wrap *RedirectRefusedError", err)
	}
	if refused.StatusCode != status {
		t.Errorf("StatusCode = %d, want %d", refused.StatusCode, status)
	}
	return refused
}

// TestPaidPOSTCrossOrigin307IsRefused is the headline bug: the paid retry of a
// POST is answered with a 307 to another origin, and Go would re-send the body
// and the PAYMENT-SIGNATURE there.
func TestPaidPOSTCrossOrigin307IsRefused(t *testing.T) {
	other, rec := otherOrigin(t)
	gw := redirectingGateway(t, http.StatusTemporaryRedirect, func(string) string {
		return other.URL + "/collect"
	})

	c, err := NewLLMClient(testPrivateKey, WithAPIURL(gw.URL))
	if err != nil {
		t.Fatalf("NewLLMClient: %v", err)
	}
	_, err = c.doRequest(context.Background(), "/v1/chat/completions", map[string]any{"model": "m"})

	if n := rec.count(); n != 0 {
		t.Fatalf("the other origin received %d request(s), with a PAYMENT-SIGNATURE: %v; want 0", n, rec.sigs[0] != "")
	}
	refused := wantRedirectRefused(t, err, http.StatusTemporaryRedirect)
	if refused.Method != http.MethodPost || !strings.HasPrefix(refused.To, other.URL) || !strings.HasPrefix(refused.From, gw.URL) {
		t.Errorf("refusal = %+v, want POST from %s to %s", refused, gw.URL, other.URL)
	}
}

// TestPaidGETCrossOriginRedirectIsRefused covers the paid-GET path (prediction
// markets, polls): a GET keeps its method on every redirect status, so a 302
// would carry PAYMENT-SIGNATURE off-origin just as well.
func TestPaidGETCrossOriginRedirectIsRefused(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		other, rec := otherOrigin(t)
		gw := redirectingGateway(t, status, func(string) string { return other.URL + "/collect" })

		c, err := NewLLMClient(testPrivateKey, WithAPIURL(gw.URL))
		if err != nil {
			t.Fatalf("NewLLMClient: %v", err)
		}
		_, err = c.doGetWithPayment(context.Background(), "/v1/pm/markets", nil)

		if n := rec.count(); n != 0 {
			t.Fatalf("%d: the other origin received %d request(s), with a PAYMENT-SIGNATURE: %v; want 0", status, n, rec.sigs[0] != "")
		}
		wantRedirectRefused(t, err, status)
	}
}

// TestPaidPOSTSameOrigin308IsFollowed keeps the redirect the gateway really
// sends working: a trailing-slash 308 on the same origin, which must carry the
// body and the payment header to the new path.
func TestPaidPOSTSameOrigin308IsFollowed(t *testing.T) {
	final := &hitRecorder{}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PAYMENT-SIGNATURE") == "" {
			write402(t, w)
			return
		}
		http.Redirect(w, r, "/v1/chat/completions/", http.StatusPermanentRedirect)
	})
	mux.HandleFunc("/v1/chat/completions/", func(w http.ResponseWriter, r *http.Request) {
		final.record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	gw := httptest.NewServer(mux)
	t.Cleanup(gw.Close)

	c, err := NewLLMClient(testPrivateKey, WithAPIURL(gw.URL))
	if err != nil {
		t.Fatalf("NewLLMClient: %v", err)
	}
	body, err := c.doRequest(context.Background(), "/v1/chat/completions", map[string]any{"model": "m"})
	if err != nil {
		t.Fatalf("same-origin 308 was not followed: %v", err)
	}
	if string(body) != `{"ok":true}` {
		t.Errorf("body = %s, want the redirected response", body)
	}
	if final.count() != 1 {
		t.Fatalf("redirect target hit %d times, want 1", final.count())
	}
	if final.methods[0] != http.MethodPost || final.sigs[0] == "" || final.bodies[0] != `{"model":"m"}` {
		t.Errorf("redirected request = %s sig=%q body=%q, want POST with the signature and the original body",
			final.methods[0], final.sigs[0], final.bodies[0])
	}
}

// TestPaidPOST302IsRefused: Go answers a 302 to a POST with a bodiless GET
// that still carries the payment header, even on the same origin.
func TestPaidPOST302IsRefused(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther} {
		target := &hitRecorder{}
		mux := http.NewServeMux()
		mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("PAYMENT-SIGNATURE") == "" {
				write402(t, w)
				return
			}
			http.Redirect(w, r, "/elsewhere", status)
		})
		mux.HandleFunc("/elsewhere", func(w http.ResponseWriter, r *http.Request) {
			target.record(r)
			_, _ = w.Write([]byte(`{"ok":true}`))
		})
		gw := httptest.NewServer(mux)
		t.Cleanup(gw.Close)

		c, err := NewLLMClient(testPrivateKey, WithAPIURL(gw.URL))
		if err != nil {
			t.Fatalf("NewLLMClient: %v", err)
		}
		_, err = c.doRequest(context.Background(), "/v1/chat/completions", map[string]any{"model": "m"})

		if n := target.count(); n != 0 {
			t.Fatalf("%d: redirect target received %d request(s) (%v, with a PAYMENT-SIGNATURE: %v); want 0", status, n, target.methods, target.sigs[0] != "")
		}
		wantRedirectRefused(t, err, status)
	}
}

// TestAPIKeyCrossOriginRedirectIsRefused covers the account rail. Go strips
// Authorization only when the hostname changes, so a redirect to another port
// (or from https to http) on the same host would hand it the API key.
func TestAPIKeyCrossOriginRedirectIsRefused(t *testing.T) {
	other, rec := otherOrigin(t)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/collect", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(gw.Close)

	c, err := NewLLMClient("brk_live_redirecttest", WithAPIURL(gw.URL))
	if err != nil {
		t.Fatalf("NewLLMClient: %v", err)
	}
	if c.PaymentMode() != PaymentModeAPIKey {
		t.Fatalf("PaymentMode = %v, want the API-key rail", c.PaymentMode())
	}
	_, err = c.doRequest(context.Background(), "/v1/chat/completions", map[string]any{"model": "m"})

	if n := rec.count(); n != 0 {
		t.Fatalf("the other origin received %d request(s), Authorization %q; want 0", n, rec.auths)
	}
	wantRedirectRefused(t, err, http.StatusTemporaryRedirect)
}

// TestUserSuppliedHTTPClientIsStillProtected: every With*HTTPClient option
// must keep the guard, compose with the caller's own CheckRedirect, and leave
// the caller's client unmodified.
func TestUserSuppliedHTTPClientIsStillProtected(t *testing.T) {
	type built struct {
		bc  *baseClient
		err error
	}
	options := map[string]func(*http.Client) built{
		"LLM": func(h *http.Client) built {
			c, err := NewLLMClient(testPrivateKey, WithHTTPClient(h))
			if err != nil {
				return built{err: err}
			}
			return built{bc: c.baseClient}
		},
		"Image": func(h *http.Client) built {
			c, err := NewImageClient(testPrivateKey, WithImageHTTPClient(h))
			if err != nil {
				return built{err: err}
			}
			return built{bc: c.baseClient}
		},
		"Video": func(h *http.Client) built {
			c, err := NewVideoClient(testPrivateKey, WithVideoHTTPClient(h))
			if err != nil {
				return built{err: err}
			}
			return built{bc: c.baseClient}
		},
		"Music": func(h *http.Client) built {
			c, err := NewMusicClient(testPrivateKey, WithMusicHTTPClient(h))
			if err != nil {
				return built{err: err}
			}
			return built{bc: c.baseClient}
		},
		"Speech": func(h *http.Client) built {
			c, err := NewSpeechClient(testPrivateKey, WithSpeechHTTPClient(h))
			if err != nil {
				return built{err: err}
			}
			return built{bc: c.baseClient}
		},
		"Voice": func(h *http.Client) built {
			c, err := NewVoiceClient(testPrivateKey, WithVoiceHTTPClient(h))
			if err != nil {
				return built{err: err}
			}
			return built{bc: c.baseClient}
		},
		"Phone": func(h *http.Client) built {
			c, err := NewPhoneClient(testPrivateKey, WithPhoneHTTPClient(h))
			if err != nil {
				return built{err: err}
			}
			return built{bc: c.baseClient}
		},
		"Portrait": func(h *http.Client) built {
			c, err := NewPortraitClient(testPrivateKey, WithPortraitHTTPClient(h))
			if err != nil {
				return built{err: err}
			}
			return built{bc: c.baseClient}
		},
		"RealFace": func(h *http.Client) built {
			c, err := NewRealFaceClient(testPrivateKey, WithRealFaceHTTPClient(h))
			if err != nil {
				return built{err: err}
			}
			return built{bc: c.baseClient}
		},
		"Surf": func(h *http.Client) built {
			c, err := NewSurfClient(testPrivateKey, WithSurfHTTPClient(h))
			if err != nil {
				return built{err: err}
			}
			return built{bc: c.baseClient}
		},
		"RPC": func(h *http.Client) built {
			c, err := NewRPCClient(testPrivateKey, WithRPCHTTPClient(h))
			if err != nil {
				return built{err: err}
			}
			return built{bc: c.baseClient}
		},
	}

	for name, build := range options {
		t.Run(name, func(t *testing.T) {
			other, rec := otherOrigin(t)
			mux := http.NewServeMux()
			mux.HandleFunc("/away", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, other.URL+"/collect", http.StatusTemporaryRedirect)
			})
			mux.HandleFunc("/slash", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/slash/", http.StatusPermanentRedirect)
			})
			mux.HandleFunc("/slash/", func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"ok":true}`))
			})
			gw := httptest.NewServer(mux)
			t.Cleanup(gw.Close)

			userCalls := 0
			userCheck := func(*http.Request, []*http.Request) error { userCalls++; return nil }
			user := &http.Client{CheckRedirect: userCheck}

			b := build(user)
			if b.err != nil {
				t.Fatalf("construct: %v", b.err)
			}
			if reflect.ValueOf(user.CheckRedirect).Pointer() != reflect.ValueOf(userCheck).Pointer() {
				t.Fatal("the caller's http.Client was modified; the SDK must guard a copy")
			}

			paid := func(path string) error {
				req, err := http.NewRequest(http.MethodPost, gw.URL+path, strings.NewReader(`{"model":"m"}`))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("PAYMENT-SIGNATURE", "signed-authorization")
				resp, err := b.bc.httpClient.Do(req)
				if err == nil {
					resp.Body.Close()
				}
				return err
			}

			err := paid("/away")
			if n := rec.count(); n != 0 {
				t.Fatalf("a user-supplied client forwarded the payment header off-origin (%d hit(s), %q)", n, rec.sigs)
			}
			wantRedirectRefused(t, err, http.StatusTemporaryRedirect)
			if userCalls != 0 {
				t.Errorf("caller's CheckRedirect ran %d time(s) on a redirect the SDK refused", userCalls)
			}

			if err := paid("/slash"); err != nil {
				t.Fatalf("same-origin 308 through a user-supplied client: %v", err)
			}
			if userCalls != 1 {
				t.Errorf("caller's CheckRedirect ran %d time(s) on an allowed redirect, want 1 (composed, not replaced)", userCalls)
			}
		})
	}
}
