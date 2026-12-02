package blockrun

// Payment terms the SDK refuses to sign, whatever the 402 says: an unbounded
// authorization window, a chain or token other than the one the signer is
// hardcoded for, an amount over the caller's per-call cap, and (on the Solana
// media paths) an unbounded run of signed polls or a completion challenge that
// changes who is paid or how much. Every refusal must happen before anything is
// signed, so each test also checks that no PAYMENT-SIGNATURE reached the server.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gagliardetto/solana-go"
)

// newTestBaseClient is a Base wallet client with no server behind it, for
// calling signPayment directly.
func newTestBaseClient(t *testing.T) *baseClient {
	t.Helper()
	c, err := NewLLMClient(testPrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	return c.baseClient
}

// recordingChatGateway answers every unpaid POST with a 402 for opt and every
// paid one with a chat completion, counting the paid ones.
func recordingChatGateway(t *testing.T, opt PaymentOption) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var paid atomic.Int32
	raw, err := json.Marshal(PaymentRequirement{X402Version: 2, Accepts: []PaymentOption{opt}, Resource: ResourceInfo{URL: "https://blockrun.ai/api/v1/chat/completions"}})
	if err != nil {
		t.Fatal(err)
	}
	header := base64.StdEncoding.EncodeToString(raw)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PAYMENT-SIGNATURE") == "" {
			w.Header().Set("payment-required", header)
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		paid.Add(1)
		_, _ = io.WriteString(w, `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &paid
}

// --- 1. Authorization lifetime ---------------------------------------------

func TestBaseSigning_RefusesUnboundedAuthorizationWindow(t *testing.T) {
	bc := newTestBaseClient(t)
	for _, secs := range []int{0, -1, 3601, 86400, 365 * 86400} {
		opt := testBasePaymentOption()
		opt.MaxTimeoutSeconds = secs
		payload, err := bc.signPayment(&opt, "https://blockrun.ai/api/v1/x", "", nil, true)
		if err == nil || payload != "" {
			t.Errorf("maxTimeoutSeconds=%d: signed (err=%v); want a refusal", secs, err)
		}
	}
	for _, secs := range []int{1, 300, 600, 3600} {
		opt := testBasePaymentOption()
		opt.MaxTimeoutSeconds = secs
		if _, err := bc.signPayment(&opt, "https://blockrun.ai/api/v1/x", "", nil, true); err != nil {
			t.Errorf("maxTimeoutSeconds=%d: %v; want it signed", secs, err)
		}
	}
}

func TestBaseSigning_ExportedSignerRefusesUnboundedWindow(t *testing.T) {
	bc := newTestBaseClient(t)
	if _, err := CreatePaymentPayload(bc.privateKey, "0x1234567890123456789012345678901234567890", "1000", "eip155:8453", "https://x", "", 0, nil, nil); err == nil {
		t.Error("CreatePaymentPayload signed a zero-second window, which would be valid for no time at all or, worse, be read as unbounded")
	}
	if _, err := CreatePaymentPayload(bc.privateKey, "0x1234567890123456789012345678901234567890", "1000", "eip155:8453", "https://x", "", 1<<30, nil, nil); err == nil {
		t.Error("CreatePaymentPayload signed a ~34-year authorization")
	}
}

func TestBaseChat_UnboundedWindowIsNeverSent(t *testing.T) {
	opt := testBasePaymentOption()
	opt.MaxTimeoutSeconds = 30 * 86400
	srv, paid := recordingChatGateway(t, opt)
	c, err := NewLLMClient(testPrivateKey, WithAPIURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Chat(context.Background(), "m", "hi"); err == nil {
		t.Fatal("chat paid against a 30-day authorization window")
	}
	if paid.Load() != 0 {
		t.Errorf("%d signed payments reached the server, want 0", paid.Load())
	}
}

// --- 2. Solana mint and network ----------------------------------------------

func TestSolanaSigning_RefusesAnyMintButUSDC(t *testing.T) {
	resetSolanaBlockhashCacheForTest(t)
	counter, srv := newRPCCounterServer(t, 6)
	for _, mint := range []string{
		"So11111111111111111111111111111111111111112",  // wrapped SOL
		solana.NewWallet().PublicKey().String(),        // an arbitrary mint
		"4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU", // devnet USDC
	} {
		payload, err := CreateSolanaPaymentPayload(testSolanaKey(t), testPaymentOption(mint), "https://x", "", nil, srv.URL)
		if err == nil || payload != "" {
			t.Errorf("mint %s: signed (err=%v); want a refusal", mint, err)
		}
	}
	if n := counter.mintCalls.Load(); n != 0 {
		t.Errorf("getAccountInfo calls = %d, want 0: an unknown mint must be refused, not looked up", n)
	}
	if n := counter.blockhashCalls.Load(); n != 0 {
		t.Errorf("getLatestBlockhash calls = %d, want 0: nothing may be built for a refused mint", n)
	}
}

func TestSolanaSigning_RefusesNonMainnetNetworks(t *testing.T) {
	resetSolanaBlockhashCacheForTest(t)
	_, srv := newRPCCounterServer(t, 6)
	for _, network := range []string{
		"solana:EtWTRABZaYq6iMfeYKouRu166VoYwO2u", // devnet
		"solana:4uhcVJyU9pJkvQyS88uRDiswHXSCkY3z", // testnet
		"solana-devnet",
		"solana:5eykt4UsFv8P8NJdTREpY1vzqKqZKvd", // truncated mainnet
		"eip155:8453",
		"",
	} {
		opt := testPaymentOption(USDCSolanaMainnet)
		opt.Network = network
		if payload, err := CreateSolanaPaymentPayload(testSolanaKey(t), opt, "https://x", "", nil, srv.URL); err == nil || payload != "" {
			t.Errorf("network %q: signed (err=%v); want a refusal", network, err)
		}
	}
	for _, network := range []string{
		"solana",
		"solana:5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp",
		"solana:5eykt4UsFv8P8NJdTREpY1vzqKqZKvdpKuc147dw2N9d",
	} {
		opt := testPaymentOption(USDCSolanaMainnet)
		opt.Network = network
		if _, err := CreateSolanaPaymentPayload(testSolanaKey(t), opt, "https://x", "", nil, srv.URL); err != nil {
			t.Errorf("network %q: %v; want it signed", network, err)
		}
	}
}

// --- 3. EVM network and asset -----------------------------------------------

func TestBaseSigning_RefusesOtherNetworksAndAssets(t *testing.T) {
	bc := newTestBaseClient(t)
	for name, mutate := range map[string]func(*PaymentOption){
		"ethereum mainnet": func(o *PaymentOption) { o.Network = "eip155:1" },
		"base sepolia":     func(o *PaymentOption) { o.Network = "eip155:84532" },
		"base-sepolia":     func(o *PaymentOption) { o.Network = "base-sepolia" },
		"arc":              func(o *PaymentOption) { o.Network = "eip155:5042" },
		"no network":       func(o *PaymentOption) { o.Network = "" },
		"another token":    func(o *PaymentOption) { o.Asset = "0xfde4C96c8593536E31F229EA8f37b2ADa2699bb2" },
		"arc usdc":         func(o *PaymentOption) { o.Asset = "0x3600000000000000000000000000000000000000" },
		"no asset":         func(o *PaymentOption) { o.Asset = "" },
	} {
		opt := testBasePaymentOption()
		mutate(&opt)
		if payload, err := bc.signPayment(&opt, "https://blockrun.ai/api/v1/x", "", nil, true); err == nil || payload != "" {
			t.Errorf("%s: signed (err=%v); want a refusal", name, err)
		}
	}
	for name, mutate := range map[string]func(*PaymentOption){
		"v1 name":             func(o *PaymentOption) { o.Network = "base" },
		"caip-2":              func(o *PaymentOption) { o.Network = "eip155:8453" },
		"lower-case asset":    func(o *PaymentOption) { o.Asset = strings.ToLower(USDCBase) },
		"upper-case hex body": func(o *PaymentOption) { o.Asset = "0x" + strings.ToUpper(USDCBase[2:]) },
	} {
		opt := testBasePaymentOption()
		mutate(&opt)
		if _, err := bc.signPayment(&opt, "https://blockrun.ai/api/v1/x", "", nil, true); err != nil {
			t.Errorf("%s: %v; want it signed", name, err)
		}
	}
}

func TestBaseChat_OtherChainIsNeverSent(t *testing.T) {
	opt := testBasePaymentOption()
	opt.Network = "eip155:1"
	srv, paid := recordingChatGateway(t, opt)
	c, err := NewLLMClient(testPrivateKey, WithAPIURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Chat(context.Background(), "m", "hi"); err == nil {
		t.Fatal("chat signed a Base-domain authorization for an Ethereum mainnet 402")
	}
	if paid.Load() != 0 {
		t.Errorf("%d signed payments reached the server, want 0", paid.Load())
	}
}

// --- 4. Bounded pay-per-poll fallback (image, music, video) --------------------

// paidPollAnswer is how a fallback paid poll is answered in the bound tests.
type paidPollAnswer struct {
	name   string
	status int
}

var unfinishedPaidPollAnswers = []paidPollAnswer{
	{"202 in_progress", http.StatusAccepted},
	{"502", http.StatusBadGateway},
	{"503", http.StatusServiceUnavailable},
	{"504", http.StatusGatewayTimeout},
}

// paidPollLog records when each signed poll reached the gateway.
type paidPollLog struct {
	mu     sync.Mutex
	at     []time.Time
	proofs int // proof polls sent after the first paid poll
}

func (l *paidPollLog) paid() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.at)
}

func (l *paidPollLog) record(r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r.Header.Get("PAYMENT-SIGNATURE") != "" {
		l.at = append(l.at, time.Now())
	} else if r.Header.Get(pollHeaderSignature) != "" && len(l.at) > 0 {
		l.proofs++
	}
}

// assertSpread checks the signed polls are spaced across the budget rather
// than spent back to back, and that the free proof was retried between them.
func (l *paidPollLog) assertSpread(t *testing.T, budget time.Duration) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.at) > solanaMaxSignedPolls {
		t.Errorf("%d signed polls reached the gateway, want at most %d", len(l.at), solanaMaxSignedPolls)
	}
	min := solanaPaidPollSpacing(budget, time.Millisecond) * 8 / 10
	for i := 1; i < len(l.at); i++ {
		if gap := l.at[i].Sub(l.at[i-1]); gap < min {
			t.Errorf("signed polls %d and %d were %v apart, want at least ~%v (budget/%d)", i, i+1, gap, min, solanaMaxSignedPolls)
		}
	}
	if len(l.at) > 1 && l.proofs == 0 {
		t.Error("the ownership proof was never retried between paid polls")
	}
}

const fallbackTestBudget = 400 * time.Millisecond

func TestSolanaPaidJob_FallbackSignsABoundedNumberOfPolls(t *testing.T) {
	for _, kind := range []struct {
		name, route, kind string
		run               func(t *testing.T, apiURL, rpcURL string) error
	}{
		{"music", "/api/v1/audio/generations", pollKindAudio, func(t *testing.T, apiURL, rpcURL string) error {
			c := newSolMusicClient(t, apiURL, rpcURL)
			c.pollBudget = fallbackTestBudget
			_, err := c.Generate(context.Background(), "a song", nil)
			return err
		}},
		{"image", "/api/v1/images/generations", pollKindImage, func(t *testing.T, apiURL, rpcURL string) error {
			c := newSolImageClient(t, apiURL, rpcURL)
			c.pollBudget = fallbackTestBudget
			_, err := c.Generate(context.Background(), "a cat", nil)
			return err
		}},
	} {
		for _, answer := range unfinishedPaidPollAnswers {
			t.Run(kind.name+"/"+answer.name, func(t *testing.T) {
				captureLog(t)
				g := newSolGateway(t, kind.route, "job-1")
				var log paidPollLog
				g.pollAnswer = func(n int, r *http.Request, w http.ResponseWriter) {
					log.record(r)
					if r.Header.Get("PAYMENT-SIGNATURE") == "" {
						w.WriteHeader(http.StatusNotFound) // the proof is refused, every time
						return
					}
					w.WriteHeader(answer.status)
					_, _ = io.WriteString(w, `{"status":"in_progress"}`)
				}
				apiURL, rpcURL := g.start()
				start := time.Now()
				err := kind.run(t, apiURL, rpcURL)
				if err == nil {
					t.Fatal("an unfinished job returned no error")
				}
				log.assertSpread(t, fallbackTestBudget)
				if elapsed := time.Since(start); elapsed < fallbackTestBudget*9/10 {
					t.Errorf("gave up after %v, before the %v budget: an honest slow job would be abandoned", elapsed, fallbackTestBudget)
				}
				// The job was paid at submit and there is no resume call, so the
				// error has to carry everything needed to fetch it by hand.
				for _, want := range []string{
					"Payment was settled at submit",
					g.defaultPollPath(),
					"x-poll-signature",
					"blockrun-poll:v1:" + kind.kind + ":job-1:<unix seconds>",
				} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("err does not contain %q: %v", want, err)
					}
				}
			})
		}
	}
}

func TestSolanaVideo_FallbackSignsABoundedNumberOfPolls(t *testing.T) {
	for _, answer := range unfinishedPaidPollAnswers {
		t.Run(answer.name, func(t *testing.T) {
			captureLog(t)
			g := newSolGateway(t, solVideoRoute, "job-1")
			var log paidPollLog
			g.pollAnswer = func(n int, r *http.Request, w http.ResponseWriter) {
				log.record(r)
				switch {
				case r.Header.Get(pollHeaderSignature) != "":
					w.WriteHeader(http.StatusBadRequest) // proof refused, every time
				case r.Header.Get("PAYMENT-SIGNATURE") == "":
					solChallenge(g, w, "in_progress")
				default:
					w.WriteHeader(answer.status)
					_, _ = io.WriteString(w, `{"status":"in_progress","payment_status":"verified"}`)
				}
			}
			apiURL, rpcURL := g.start()
			c := solVideoClient(t, apiURL, rpcURL)
			c.pollBudget = fallbackTestBudget
			start := time.Now()
			_, err := c.Generate(context.Background(), "a cat", nil)
			if err == nil {
				t.Fatal("an unfinished job returned no error")
			}
			log.assertSpread(t, fallbackTestBudget)
			// A paid poll answered 502/503/504 also counts as a refusal
			// (solanaMaxPaidPollRefusals), so the job may stop at the last
			// payment instead of the deadline. Either way the payments were
			// spread across the budget, not spent in its first moments.
			if n := log.paid(); n < solanaMaxSignedPolls {
				if elapsed := time.Since(start); elapsed < fallbackTestBudget*9/10 {
					t.Errorf("gave up after %v and %d payments, before the %v budget", elapsed, n, fallbackTestBudget)
				}
			}
			for _, want := range []string{"may have settled", "x-poll-signature", "blockrun-poll:v1:video:job-1:<unix seconds>"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err does not contain %q: %v", want, err)
				}
			}
		})
	}
}

// --- 5. Video completion challenge bound to the submit ------------------------

func TestSolanaVideo_ChallengeForAnotherPayeeOrAmountIsNotSigned(t *testing.T) {
	for name, mutate := range map[string]func(*PaymentOption){
		"payTo":  func(o *PaymentOption) { o.PayTo = solana.NewWallet().PublicKey().String() },
		"amount": func(o *PaymentOption) { o.Amount = "1000000" },
	} {
		t.Run(name, func(t *testing.T) {
			g := newSolGateway(t, solVideoRoute, "job-1")
			// The submit's terms are the gateway's prHeader; the completion
			// challenge changes one field of them.
			raw, _ := base64.StdEncoding.DecodeString(g.prHeader)
			var pr PaymentRequirement
			if err := json.Unmarshal(raw, &pr); err != nil {
				t.Fatal(err)
			}
			mutate(&pr.Accepts[0])
			changed, _ := json.Marshal(pr)
			other := base64.StdEncoding.EncodeToString(changed)
			g.pollAnswer = func(n int, r *http.Request, w http.ResponseWriter) {
				if r.Header.Get("PAYMENT-SIGNATURE") != "" {
					t.Error("a payment was signed against changed terms")
				}
				w.Header().Set("payment-required", other)
				w.WriteHeader(http.StatusPaymentRequired)
				_, _ = io.WriteString(w, `{"status":"completed"}`)
			}
			apiURL, rpcURL := g.start()
			c := solVideoClient(t, apiURL, rpcURL)
			_, err := c.Generate(context.Background(), "a cat", nil)
			var pe *PaymentError
			if !errors.As(err, &pe) || !strings.Contains(err.Error(), "submitted") {
				t.Fatalf("err = %v", err)
			}
			if got := c.GetSpending(); got.Calls != 0 {
				t.Errorf("spending = %+v", got)
			}
		})
	}
}
