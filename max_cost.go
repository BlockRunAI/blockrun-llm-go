package blockrun

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
)

// usdcMicroPerUSD converts USD to USDC base units. Both rails pay six-decimal
// USDC (the signers refuse any other token), so a 402's amount is always
// micro-USD.
const usdcMicroPerUSD = 1_000_000

// maxCostCap is a client's per-payment ceiling, in USDC base units.
type maxCostCap struct {
	usd float64
	// micro is the ceiling in USDC base units. -1 refuses every payment: the
	// cap given was negative or NaN, and a cap that cannot be read must not
	// silently mean "no cap".
	micro *big.Int
}

// MaxCostExceededError is returned when a 402 asks for more than the cap set
// with WithMaxCostPerCall (or a per-client twin such as WithImageMaxCostPerCall).
// It is returned before anything is signed, so no payment left the machine and
// the request was not re-sent.
type MaxCostExceededError struct {
	// Amount is what the 402 asked for, in USDC base units (1 = $0.000001).
	Amount string
	// MaxCostUSD is the cap the client was configured with.
	MaxCostUSD float64
}

func (e *MaxCostExceededError) Error() string {
	asked := e.Amount
	if n, ok := new(big.Float).SetString(e.Amount); ok {
		asked = "$" + new(big.Float).Quo(n, big.NewFloat(usdcMicroPerUSD)).Text('f', 6)
	} else {
		asked += " (USDC base units)"
	}
	return fmt.Sprintf("Payment refused: the endpoint asked for %s, above this client's per-call cap of $%.6f (WithMaxCostPerCall). Nothing was signed or sent.", asked, e.MaxCostUSD)
}

// setMaxCostPerCall installs the per-call cap. +Inf removes it; a negative or
// NaN cap refuses every payment rather than being read as "no cap".
func (bc *baseClient) setMaxCostPerCall(usd float64) {
	switch {
	case math.IsNaN(usd) || usd < 0:
		bc.maxCostPerCall = &maxCostCap{usd: usd, micro: big.NewInt(-1)}
	case math.IsInf(usd, 1) || math.IsInf(usd*usdcMicroPerUSD, 1):
		bc.maxCostPerCall = nil
	default:
		// Round to the nearest base unit: a cap of $0.29 is 290000, not the
		// 289999 a truncation of 0.29*1e6 would give.
		micro, _ := new(big.Float).SetFloat64(math.Round(usd * usdcMicroPerUSD)).Int(nil)
		bc.maxCostPerCall = &maxCostCap{usd: usd, micro: micro}
	}
}

// checkMaxCostPerCall refuses an amount (USDC base units, as the 402 states
// it) above the client's cap. It runs in signPayment, before either rail signs.
func (bc *baseClient) checkMaxCostPerCall(amount string) error {
	limit := bc.maxCostPerCall
	if limit == nil {
		return nil
	}
	asked, ok := new(big.Int).SetString(strings.TrimSpace(amount), 10)
	if !ok {
		return &PaymentError{Message: fmt.Sprintf("invalid amount %q in payment requirements", amount)}
	}
	if asked.Cmp(limit.micro) > 0 {
		return &MaxCostExceededError{Amount: amount, MaxCostUSD: limit.usd}
	}
	return nil
}

// paymentSignError reports a failure to sign a submit's payment. A spend-cap
// refusal keeps its own type so callers can tell "over my limit" from "could
// not pay"; anything else is a PaymentError, as before.
func paymentSignError(err error) error {
	var capErr *MaxCostExceededError
	if errors.As(err, &capErr) {
		return capErr
	}
	return &PaymentError{Message: fmt.Sprintf("Failed to create payment: %v", err)}
}

// WithMaxCostPerCall caps what one payment may cost, in USD. A 402 asking for
// more is refused with *MaxCostExceededError before anything is signed, on the
// Base and Solana wallet rails alike. The cap is per payment, not per session.
// A cap of 0 refuses every paid call, and a negative or NaN cap does the same.
// It has no effect on the API-key rail, where nothing is signed locally.
func WithMaxCostPerCall(usd float64) ClientOption {
	return func(c *LLMClient) { c.setMaxCostPerCall(usd) }
}
