package blockrun

// WithMaxCostPerCall and its per-client twins: a 402 asking for more than the
// cap is refused with *MaxCostExceededError before anything is signed, on both
// wallet rails.

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
)

func TestMaxCostPerCall_BaseRefusesOverCapAndSendsNothing(t *testing.T) {
	opt := testBasePaymentOption() // 1000 micro-USDC = $0.001
	srv, paid := recordingChatGateway(t, opt)

	over, err := NewLLMClient(testPrivateKey, WithAPIURL(srv.URL), WithMaxCostPerCall(0.0009))
	if err != nil {
		t.Fatal(err)
	}
	_, err = over.Chat(context.Background(), "m", "hi")
	var capErr *MaxCostExceededError
	if !errors.As(err, &capErr) {
		t.Fatalf("err = %T %v; want *MaxCostExceededError", err, err)
	}
	if capErr.Amount != "1000" || capErr.MaxCostUSD != 0.0009 {
		t.Errorf("error = %+v", capErr)
	}
	if paid.Load() != 0 {
		t.Fatalf("%d signed payments reached the server, want 0", paid.Load())
	}
	if got := over.GetSpending(); got.Calls != 0 {
		t.Errorf("spending = %+v", got)
	}

	exact, err := NewLLMClient(testPrivateKey, WithAPIURL(srv.URL), WithMaxCostPerCall(0.001))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exact.Chat(context.Background(), "m", "hi"); err != nil {
		t.Fatalf("a call priced exactly at the cap was refused: %v", err)
	}
	if paid.Load() != 1 {
		t.Errorf("%d paid calls, want 1", paid.Load())
	}
}

func TestMaxCostPerCall_SolanaRefusesOverCapAndSendsNothing(t *testing.T) {
	resetSolanaBlockhashCacheForTest(t)
	counter, rpc := newRPCCounterServer(t, 6)
	opt := *testPaymentOption(USDCSolanaMainnet) // 1000 micro-USDC = $0.001
	srv, paid := recordingChatGateway(t, opt)

	c, err := NewLLMClientSolana(testSolanaKey(t), rpc.URL, WithAPIURL(srv.URL), WithMaxCostPerCall(0.0005))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Chat(context.Background(), "m", "hi")
	var capErr *MaxCostExceededError
	if !errors.As(err, &capErr) {
		t.Fatalf("err = %T %v; want *MaxCostExceededError", err, err)
	}
	if paid.Load() != 0 || counter.blockhashCalls.Load() != 0 {
		t.Errorf("paid=%d blockhash fetches=%d; want nothing built or sent", paid.Load(), counter.blockhashCalls.Load())
	}

	under, err := NewLLMClientSolana(testSolanaKey(t), rpc.URL, WithAPIURL(srv.URL), WithMaxCostPerCall(0.01))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := under.Chat(context.Background(), "m", "hi"); err != nil {
		t.Fatalf("a call under the cap was refused: %v", err)
	}
	if paid.Load() != 1 {
		t.Errorf("%d paid calls, want 1", paid.Load())
	}
}

func TestMaxCostPerCall_MediaClientsRefuseOverCap(t *testing.T) {
	opt := testBasePaymentOption()
	opt.Amount = "40000" // $0.04
	for name, apply := range map[string]func(*baseClient){
		"image":    func(b *baseClient) { WithImageMaxCostPerCall(0.02)(&ImageClient{baseClient: b}) },
		"video":    func(b *baseClient) { WithVideoMaxCostPerCall(0.02)(&VideoClient{baseClient: b}) },
		"music":    func(b *baseClient) { WithMusicMaxCostPerCall(0.02)(&MusicClient{baseClient: b}) },
		"speech":   func(b *baseClient) { WithSpeechMaxCostPerCall(0.02)(&SpeechClient{baseClient: b}) },
		"voice":    func(b *baseClient) { WithVoiceMaxCostPerCall(0.02)(&VoiceClient{baseClient: b}) },
		"phone":    func(b *baseClient) { WithPhoneMaxCostPerCall(0.02)(&PhoneClient{baseClient: b}) },
		"realface": func(b *baseClient) { WithRealFaceMaxCostPerCall(0.02)(&RealFaceClient{baseClient: b}) },
		"portrait": func(b *baseClient) { WithPortraitMaxCostPerCall(0.02)(&PortraitClient{baseClient: b}) },
		"surf":     func(b *baseClient) { WithSurfMaxCostPerCall(0.02)(&SurfClient{baseClient: b}) },
		"rpc":      func(b *baseClient) { WithRPCMaxCostPerCall(0.02)(&RPCClient{baseClient: b}) },
		"anthropic": func(b *baseClient) {
			WithAnthropicMaxCostPerCall(0.02)(&AnthropicClient{baseClient: b})
		},
	} {
		bc := newTestBaseClient(t)
		apply(bc)
		var capErr *MaxCostExceededError
		if _, err := bc.signPayment(&opt, "https://blockrun.ai/api/v1/x", "", nil, true); !errors.As(err, &capErr) {
			t.Errorf("%s: err = %v; want *MaxCostExceededError", name, err)
		}
	}
}

func TestMaxCostPerCall_InvalidCapRefusesEverything(t *testing.T) {
	opt := testBasePaymentOption()
	opt.Amount = "1"
	for _, usd := range []float64{0, -1, math.NaN()} {
		bc := newTestBaseClient(t)
		c := &LLMClient{baseClient: bc}
		WithMaxCostPerCall(usd)(c)
		var capErr *MaxCostExceededError
		if _, err := bc.signPayment(&opt, "https://blockrun.ai/api/v1/x", "", nil, true); !errors.As(err, &capErr) {
			t.Errorf("cap %v: err = %v; want every payment refused", usd, err)
		}
	}
}

func TestMaxCostExceededError_FormatsInvalidCaps(t *testing.T) {
	for usd, want := range map[float64]string{
		math.NaN(): "NaN (an invalid cap",
		-1:         "-1 (a negative cap",
		0.0009:     "$0.000900",
	} {
		msg := (&MaxCostExceededError{Amount: "1000", MaxCostUSD: usd}).Error()
		if !strings.Contains(msg, want) || strings.Contains(msg, "$NaN") || strings.Contains(msg, "$-") {
			t.Errorf("cap %v: %q", usd, msg)
		}
		if !strings.Contains(msg, "$0.001000") {
			t.Errorf("cap %v: amount not shown in dollars: %q", usd, msg)
		}
	}
}
