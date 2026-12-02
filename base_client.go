package blockrun

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

// baseClient contains the shared fields and methods for all BlockRun clients.
// It handles HTTP requests, x402 payment negotiation, and spending tracking.
//
// The default chain is Base (EIP-712 signing with privateKey). When chain is
// "solana" the client pays USDC on Solana instead: privateKey is nil, solanaKey
// holds the bs58 signing key, and address is the bs58 public key.
type baseClient struct {
	privateKey      *ecdsa.PrivateKey
	address         string
	apiURL          string
	httpClient      *http.Client
	cache           *Cache
	mu              sync.Mutex
	sessionTotalUSD float64
	sessionCalls    int
	costLog         *CostLog

	// apiKey is a BlockRun API key (brk_...). When set the client is on the
	// account rail: requests carry it as a Bearer token to api.blockrun.ai and
	// draw prepaid credit, privateKey/solanaKey are nil, and nothing is signed
	// locally. See apikey.go.
	apiKey string

	// chain is "base" (default) or "solana".
	chain string
	// solanaKey is the bs58 Solana signing key (only set when chain == "solana").
	solanaKey string
	// solanaRPCURL fetches the recent blockhash while signing (chain == "solana").
	solanaRPCURL string

	// maxCostPerCall is the opt-in per-payment cap set by WithMaxCostPerCall
	// and its per-client twins; nil means no cap. See max_cost.go.
	maxCostPerCall *maxCostCap
}

// jobPollBudget and jobPollInterval bound a job that answers 202 to a plain
// POST (music on Base and the account rail). Image and video set their own.
var (
	jobPollBudget   = 300 * time.Second
	jobPollInterval = 3 * time.Second
)

// chainSolana and chainBase identify the two payment chains this SDK signs for.
const (
	chainSolana = "solana"
	chainBase   = "base"
)

// isSolana reports whether this client pays on Solana.
func (bc *baseClient) isSolana() bool { return bc.chain == chainSolana }

// resolvedChain names the chain this client signs on. chain is left empty by
// newBaseClient, so Base is the default.
func (bc *baseClient) resolvedChain() string {
	if bc.chain == "" {
		return chainBase
	}
	return bc.chain
}

// extractPaymentDetails picks the option from a 402 that this client can
// actually sign. Selecting purely on the server's ordering hands a Solana
// client a Base option whenever a gateway lists Base first, and vice versa.
func (bc *baseClient) extractPaymentDetails(req *PaymentRequirement) (*PaymentOption, error) {
	return ExtractPaymentDetailsForChain(req, bc.resolvedChain())
}

// requireBaseGateway refuses a family sol.blockrun.ai does not serve. Those routes
// answer the gateway's HTML 404 there, which says nothing about why.
func (bc *baseClient) requireBaseGateway(family string) error {
	if !bc.isSolana() {
		return nil
	}
	return &ValidationError{
		Field:   "client",
		Message: family + " is not served by the Solana gateway. Use NewLLMClient (Base) or an API key for this call.",
	}
}

// hasWallet reports whether a signing key is configured for the resolved chain.
// Base signs with privateKey (secp256k1); Solana signs with solanaKey (ed25519)
// and leaves privateKey nil, so a privateKey-only check silently locks Solana
// clients out of every paid endpoint.
func (bc *baseClient) hasWallet() bool {
	if bc.isAPIKey() {
		return false
	}
	if bc.isSolana() {
		return bc.solanaKey != ""
	}
	return bc.privateKey != nil
}

// newBaseClient creates a new baseClient with the given private key, API URL, and timeout.
//
// If privateKey is empty, it checks BLOCKRUN_WALLET_KEY then BASE_CHAIN_WALLET_KEY env vars.
// If apiURL is empty, DefaultAPIURL is used; BLOCKRUN_API_URL env var can override.
func newBaseClient(privateKey, apiURL string, timeout time.Duration) (*baseClient, error) {
	// The account rail is checked first, and before any wallet variable is
	// read: an API key is a complete credential on its own, so demanding a
	// private key alongside it would make every API-key user invent a wallet
	// they never use. apiURL is honoured when the caller passed one so a
	// self-hosted account gateway still works.
	apiKey, keyErr := resolveAPIKey(privateKey)
	if keyErr != nil {
		return nil, keyErr
	}
	if key := apiKey; key != "" {
		bc := newAPIKeyBaseClient(key, timeout)
		if apiURL != "" {
			bc.apiURL = strings.TrimSuffix(apiURL, "/")
		}
		return bc, nil
	}

	// Get private key from param or environment
	key := privateKey
	if key == "" {
		key = os.Getenv("BLOCKRUN_WALLET_KEY")
	}
	if key == "" {
		key = os.Getenv("BASE_CHAIN_WALLET_KEY")
	}
	if key == "" {
		return nil, &ValidationError{
			Field:   "privateKey",
			Message: "Private key required. Pass privateKey parameter or set BLOCKRUN_WALLET_KEY environment variable. NOTE: Your key never leaves your machine - only signatures are sent.",
		}
	}

	// Parse private key
	key = strings.TrimPrefix(key, "0x")
	ecdsaKey, err := crypto.HexToECDSA(key)
	if err != nil {
		return nil, &ValidationError{
			Field:   "privateKey",
			Message: fmt.Sprintf("Invalid private key format: %v", err),
		}
	}

	// Get wallet address
	address := crypto.PubkeyToAddress(ecdsaKey.PublicKey).Hex()

	// Determine API URL
	if apiURL == "" {
		apiURL = DefaultAPIURL
	}

	bc := &baseClient{
		privateKey: ecdsaKey,
		address:    address,
		apiURL:     apiURL,
		httpClient: &http.Client{Timeout: timeout},
		costLog:    NewCostLog(),
	}

	return bc, nil
}

// newSolanaBaseClient creates a baseClient that pays USDC on Solana.
//
// If solanaKey is empty it is loaded via LoadSolanaWallet (SOLANA_WALLET_KEY →
// ~/.*/solana-wallet.json → ~/.blockrun/.solana-session). If apiURL is empty,
// DefaultSolanaAPIURL is used; BLOCKRUN_SOLANA_API_URL can override. If rpcURL is
// empty, DefaultSolanaRPCURL is used; SOLANA_RPC_URL can override.
func newSolanaBaseClient(solanaKey, apiURL, rpcURL string, timeout time.Duration) (*baseClient, error) {
	// An API key answers the chain question rather than being answered by it:
	// api.blockrun.ai settles from credit, so there is no Solana transfer to
	// sign and no reason for NewXClientSolana to refuse the key. rpcURL is
	// dropped on purpose — nothing on this rail needs a blockhash.
	apiKey, keyErr := resolveAPIKey(solanaKey)
	if keyErr != nil {
		return nil, keyErr
	}
	if key := apiKey; key != "" {
		bc := newAPIKeyBaseClient(key, timeout)
		if apiURL != "" {
			bc.apiURL = strings.TrimSuffix(apiURL, "/")
		}
		return bc, nil
	}

	key := solanaKey
	if key == "" {
		loaded, err := LoadSolanaWallet()
		if err != nil {
			return nil, &ValidationError{Field: "privateKey", Message: fmt.Sprintf("Failed to load Solana wallet: %v", err)}
		}
		key = loaded
	}
	if key == "" {
		return nil, &ValidationError{
			Field:   "privateKey",
			Message: "Solana private key required. Pass privateKey, set SOLANA_WALLET_KEY, or create ~/.blockrun/.solana-session. NOTE: Your key never leaves your machine - only signatures are sent.",
		}
	}

	address, err := GetSolanaPublicKey(key)
	if err != nil {
		return nil, &ValidationError{Field: "privateKey", Message: fmt.Sprintf("Invalid Solana private key: %v", err)}
	}

	if apiURL == "" {
		apiURL = DefaultSolanaAPIURL
	}
	if rpcURL == "" {
		rpcURL = strings.TrimSpace(os.Getenv("SOLANA_RPC_URL"))
	}
	if rpcURL == "" {
		rpcURL = DefaultSolanaRPCURL
	}

	return &baseClient{
		address:      address,
		apiURL:       strings.TrimSuffix(apiURL, "/"),
		httpClient:   &http.Client{Timeout: timeout},
		costLog:      NewCostLog(),
		chain:        chainSolana,
		solanaKey:    key,
		solanaRPCURL: rpcURL,
	}, nil
}

// checkEnvAPIURL overrides apiURL with the chain's API-URL env var if still at
// the chain default. Called after options are applied so user-set URLs win.
func (bc *baseClient) checkEnvAPIURL() {
	// BLOCKRUN_API_URL / BLOCKRUN_SOLANA_API_URL name x402 gateways. An
	// API-key client sends its key to whatever host it is pointed at, so
	// following those here would leak the key to a host the developer set for
	// an entirely different rail. EnvAPIKeyURL is the override for this one,
	// and newAPIKeyBaseClient already applied it.
	if bc.isAPIKey() {
		return
	}
	if bc.isSolana() {
		if envURL := os.Getenv("BLOCKRUN_SOLANA_API_URL"); envURL != "" && bc.apiURL == DefaultSolanaAPIURL {
			bc.apiURL = strings.TrimSuffix(envURL, "/")
		}
		return
	}
	if envURL := os.Getenv("BLOCKRUN_API_URL"); envURL != "" && bc.apiURL == DefaultAPIURL {
		bc.apiURL = strings.TrimSuffix(envURL, "/")
	}
}

// createPaymentPayload signs an x402 payment for the resolved chain. Base uses
// EIP-712 (secp256k1); Solana uses the SVM exact scheme (ed25519). This is the
// single signing entry point shared by every payment retry path.
func (bc *baseClient) createPaymentPayload(option *PaymentOption, resourceURL, description string, extensions map[string]any) (string, error) {
	return bc.signPayment(option, resourceURL, description, extensions, true)
}

// signPayment is createPaymentPayload with control over the Solana
// server-provided-blockhash fast path (see createSolanaPaymentPayload).
// allowServerBlockhash is ignored on Base.
func (bc *baseClient) signPayment(option *PaymentOption, resourceURL, description string, extensions map[string]any, allowServerBlockhash bool) (string, error) {
	// Every payment path funnels through here, so this is the one place the
	// no-wallet invariant cannot be bypassed. Without it a keyless Base client
	// reaches CreatePaymentPayload and nil-derefs on privateKey.PublicKey,
	// panicking the caller's goroutine instead of returning an error. The
	// exported constructors always set a key, so this is defence in depth —
	// but the guard belongs at the choke point, not at one of six call sites.
	if !bc.hasWallet() {
		return "", &PaymentError{Message: "endpoint returned 402 but no wallet is configured"}
	}
	if option == nil {
		return "", &PaymentError{Message: "nil payment option"}
	}
	// Every term below comes from a 402, which whoever answers the request
	// writes. Each is checked before anything is signed, so a refusal means
	// nothing left the machine. The Solana signer pins its own network and mint
	// (checkSolanaTerms) because CreateSolanaPaymentPayload is exported too.
	if !bc.isSolana() {
		if err := checkBaseTerms(option); err != nil {
			return "", err
		}
	}
	if err := bc.checkMaxCostPerCall(option.Amount); err != nil {
		return "", err
	}
	if bc.isSolana() {
		return createSolanaPaymentPayload(bc.solanaKey, option, resourceURL, description, extensions, bc.solanaRPCURL, allowServerBlockhash)
	}
	return CreatePaymentPayload(
		bc.privateKey,
		option.PayTo,
		option.Amount,
		option.Network,
		resourceURL,
		description,
		option.MaxTimeoutSeconds,
		option.Extra,
		extensions,
	)
}

// GetWalletAddress returns the wallet address being used for payments, or the
// empty string on the account rail, where payments come from prepaid credit and
// there is no address.
func (bc *baseClient) GetWalletAddress() string {
	return bc.address
}

// GetSpending returns session spending information.
//
// On the wallet rail both fields are exact: every paid call signs a known
// amount, so TotalUSD is what was actually settled and Calls counts the paid
// ones.
//
// On the account rail neither field can be that: the client is not told what a
// call cost. Calls counts every request the gateway answered, free models
// included, because nothing in the response distinguishes them. TotalUSD covers
// only the endpoints that publish a settled `price` in their body — the image
// and video families do; chat, /v1/messages, search and most data endpoints do
// not, being billed post-hoc from usage at the account's contracted rate, which
// the SDK does not hold and must not guess. Treat it as a floor, and
// user.blockrun.ai as the authority on what an account has spent.
func (bc *baseClient) GetSpending() Spending {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	return Spending{
		TotalUSD: bc.sessionTotalUSD,
		Calls:    bc.sessionCalls,
	}
}

// doRequest makes a POST request to the given endpoint with automatic x402
// payment handling. It returns the raw response bytes for the caller to unmarshal.
func (bc *baseClient) doRequest(ctx context.Context, endpoint string, body map[string]any) ([]byte, error) {
	data, _, err := bc.doRequestHeaders(ctx, endpoint, body)
	return data, err
}

// doRequestHeaders is doRequest plus the final HTTP response headers, for
// endpoints that surface gateway metadata in headers (e.g. /v1/rpc/{network}
// returns X-Network / X-Cache / X-Payment-Receipt). Headers are nil when the
// response was served from the local cache.
func (bc *baseClient) doRequestHeaders(ctx context.Context, endpoint string, body map[string]any) ([]byte, http.Header, error) {
	// Check cache before making request
	if bc.cache != nil {
		if cached, ok := bc.cache.Get(endpoint, body); ok {
			return cached, nil, nil
		}
	}

	url := bc.apiURL + endpoint

	// Encode body
	jsonBody, err := json.Marshal(body)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to encode request body: %w", err)
	}

	// First attempt (will likely return 402)
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(jsonBody))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	bc.applyAuth(req)

	resp, err := bc.httpClient.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	// Handle 402 Payment Required
	if resp.StatusCode == http.StatusPaymentRequired {
		if bc.isAPIKey() {
			refusal, _ := io.ReadAll(resp.Body)
			return nil, nil, apiKeyPaymentError(refusal)
		}
		return bc.handlePaymentAndRetryHeaders(ctx, url, jsonBody, resp)
	}

	// Account rail: the key is the payment, so a slow job (music) answers 202
	// { id, poll_url } to the first POST, already billed. It is followed here;
	// reading it as an error would invite a retry that bills again.
	if resp.StatusCode == http.StatusAccepted && bc.isAPIKey() {
		submitBody, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to read response: %w", err)
		}
		return bc.pollAsyncJob(ctx, asyncJob{
			label:        "Generation",
			endpoint:     endpoint,
			submitBody:   submitBody,
			submitStatus: resp.StatusCode,
			budget:       jobPollBudget,
			interval:     jobPollInterval,
		})
	}

	// Handle other errors
	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, nil, &APIError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("API error: %s", string(bodyBytes)),
		}
	}

	// Read successful response
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}

	bc.recordAPIKeyCost(data, endpoint)

	// Store in cache
	if bc.cache != nil {
		bc.cache.Set(endpoint, body, data)
	}

	return data, resp.Header, nil
}

// doGet makes a GET request to the given endpoint and returns raw response bytes.
func (bc *baseClient) doGet(ctx context.Context, endpoint string) ([]byte, error) {
	// Check cache before making request
	if bc.cache != nil {
		if cached, ok := bc.cache.Get(endpoint, nil); ok {
			return cached, nil
		}
	}

	url := bc.apiURL + endpoint

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	bc.applyAuth(req)

	resp, err := bc.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, &APIError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("API error: %s", string(bodyBytes)),
		}
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	// Store in cache
	if bc.cache != nil {
		bc.cache.Set(endpoint, nil, data)
	}

	return data, nil
}

// cacheQueryBody reshapes a GET's query map into the map[string]any the cache
// keys on. Without it every query on one endpoint would share a cache entry and
// serve another query's response.
func cacheQueryBody(query map[string]string) map[string]any {
	if len(query) == 0 {
		return nil
	}
	body := make(map[string]any, len(query))
	for k, v := range query {
		body[k] = v
	}
	return body
}

// doGetWithPayment issues a GET, and if it comes back 402, signs the payment
// and retries. This is used for Pyth-backed market-data endpoints where the
// same path may be free (crypto/fx/commodity) or paid (stocks/usstock).
//
// The cache is consulted on the way in and populated on the way out, on both
// the free and the paid branch. It matters more here than on doGet: a miss on
// this path costs real USDC, not just latency.
func (bc *baseClient) doGetWithPayment(ctx context.Context, endpoint string, query map[string]string) ([]byte, error) {
	cacheBody := cacheQueryBody(query)
	if bc.cache != nil {
		if cached, ok := bc.cache.Get(endpoint, cacheBody); ok {
			return cached, nil
		}
	}

	url, err := buildRequestURL(bc.apiURL, endpoint, query)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	bc.applyAuth(req)

	resp, err := bc.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusPaymentRequired {
		if bc.isAPIKey() {
			refusal, _ := io.ReadAll(resp.Body)
			return nil, apiKeyPaymentError(refusal)
		}
		// Kept alongside the signPayment guard on purpose: bailing here skips
		// parsing the 402 body, so a keyless client gets "no wallet is
		// configured" rather than whatever parse error a malformed 402 would
		// produce first. signPayment holds the invariant; this holds the
		// message.
		if !bc.hasWallet() {
			return nil, &PaymentError{Message: "endpoint returned 402 but no wallet is configured"}
		}
		data, err := bc.handleGetPaymentAndRetry(ctx, url, resp)
		if err != nil {
			return nil, err
		}
		if bc.cache != nil {
			bc.cache.Set(endpoint, cacheBody, data)
		}
		return data, nil
	}

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, &APIError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("API error: %s", string(bodyBytes)),
		}
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	bc.recordAPIKeyCost(data, endpoint)
	if bc.cache != nil {
		bc.cache.Set(endpoint, cacheBody, data)
	}
	return data, nil
}

// handleGetPaymentAndRetry mirrors handlePaymentAndRetry for GET requests
// (no body to re-send; PAYMENT-SIGNATURE rides on a second GET to the same URL).
func (bc *baseClient) handleGetPaymentAndRetry(ctx context.Context, url string, resp *http.Response) ([]byte, error) {
	body, _ := io.ReadAll(resp.Body)
	paymentHeader := paymentRequirementsFrom(resp.Header.Get("payment-required"), body)
	if paymentHeader == "" {
		return nil, &PaymentError{Message: "402 response but no payment requirements found"}
	}

	paymentReq, err := ParsePaymentRequired(paymentHeader)
	if err != nil {
		return nil, &PaymentError{Message: fmt.Sprintf("Failed to parse payment requirements: %v", err)}
	}
	paymentOption, err := bc.extractPaymentDetails(paymentReq)
	if err != nil {
		return nil, &PaymentError{Message: fmt.Sprintf("Failed to extract payment details: %v", err)}
	}

	resourceURL := paymentReq.Resource.URL
	if resourceURL == "" {
		resourceURL = url
	}

	paymentPayload, err := bc.createPaymentPayload(paymentOption, resourceURL, paymentReq.Resource.Description, paymentReq.Extensions)
	if err != nil {
		return nil, paymentSignError(err)
	}

	retryReq, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create retry request: %w", err)
	}
	retryReq.Header.Set("PAYMENT-SIGNATURE", paymentPayload)

	retryResp, err := bc.httpClient.Do(retryReq)
	if err != nil {
		return nil, fmt.Errorf("paid request failed in transit, so the payment may have settled; check your wallet before retrying: %w", err)
	}
	defer retryResp.Body.Close()

	if retryResp.StatusCode == http.StatusPaymentRequired {
		return nil, &PaymentError{Message: "Payment was rejected. Check your wallet balance."}
	}
	if retryResp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(retryResp.Body)
		return nil, &APIError{
			StatusCode: retryResp.StatusCode,
			Message:    paidFailureMessage(retryResp.Header, bodyBytes),
		}
	}

	respBytes, err := io.ReadAll(retryResp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	endpoint := strings.TrimPrefix(url, bc.apiURL)
	if idx := strings.Index(endpoint, "?"); idx != -1 {
		endpoint = endpoint[:idx]
	}
	bc.recordPaidCall(retryResp.Header, paymentOption.Amount, endpoint)

	return respBytes, nil
}

// buildRequestURL joins endpoint onto apiURL and appends query.
//
// Every part that a caller can influence is escaped by net/url: the endpoint is
// set as url.URL.Path, so it is escaped as a path (slashes kept, "?" and "#"
// escaped) and cannot rewrite the request target; url.Values.Encode escapes
// query keys as well as values, so a key cannot forge extra parameters. Encode
// also sorts by key, which makes the request string deterministic — a bare map
// range used to leak Go's iteration order into every URL.
func buildRequestURL(apiURL, endpoint string, query map[string]string) (string, error) {
	u, err := url.Parse(apiURL)
	if err != nil {
		return "", fmt.Errorf("invalid API URL %q: %w", apiURL, err)
	}

	u.Path = strings.TrimSuffix(u.Path, "/") + "/" + strings.TrimPrefix(endpoint, "/")
	// Path is authoritative from here; a stale RawPath would be re-used verbatim.
	u.RawPath = ""

	if len(query) > 0 {
		values := make(url.Values, len(query))
		for k, v := range query {
			values.Set(k, v)
		}
		u.RawQuery = values.Encode()
	}

	return u.String(), nil
}

// paymentRequirementsFrom returns the x402 payment-requirements payload of a
// 402 response: the payment-required header when present, else the JSON body.
//
// The body fallback exists for gateways that answer with requirements inline
// rather than in a header. Two body shapes are recognised — the requirement
// nested under "x402", and a bare requirement with a top-level "accepts" — and
// each is returned as the JSON that ParsePaymentRequired should see. Every
// payment path shares this one copy: the previous per-path copies disagreed on
// whether to marshal respBody["x402"] or the whole body, so at most one of them
// could have been right.
//
// The return value is "" when the response carries no requirements at all.
func paymentRequirementsFrom(header string, body []byte) string {
	if header != "" {
		return header
	}
	var respBody map[string]any
	if err := json.Unmarshal(body, &respBody); err != nil {
		return ""
	}
	if nested, ok := respBody["x402"]; ok {
		if jsonBytes, err := json.Marshal(nested); err == nil {
			return string(jsonBytes)
		}
		return ""
	}
	if _, ok := respBody["accepts"]; ok {
		if jsonBytes, err := json.Marshal(respBody); err == nil {
			return string(jsonBytes)
		}
	}
	return ""
}

// handlePaymentAndRetry handles a 402 response by signing a payment and retrying.
func (bc *baseClient) handlePaymentAndRetry(ctx context.Context, url string, body []byte, resp *http.Response) ([]byte, error) {
	data, _, err := bc.handlePaymentAndRetryHeaders(ctx, url, body, resp)
	return data, err
}

// handlePaymentAndRetryHeaders is handlePaymentAndRetry plus the retry
// response headers (settlement receipt, gateway metadata).
func (bc *baseClient) handlePaymentAndRetryHeaders(ctx context.Context, url string, body []byte, resp *http.Response) ([]byte, http.Header, error) {
	// Payment requirements: the header if the gateway sent one, else the body.
	respBody, _ := io.ReadAll(resp.Body)
	paymentHeader := paymentRequirementsFrom(resp.Header.Get("payment-required"), respBody)
	if paymentHeader == "" {
		return nil, nil, &PaymentError{Message: "402 response but no payment requirements found"}
	}

	// Parse payment requirements
	paymentReq, err := ParsePaymentRequired(paymentHeader)
	if err != nil {
		return nil, nil, &PaymentError{Message: fmt.Sprintf("Failed to parse payment requirements: %v", err)}
	}

	// Extract the option this client's chain can sign
	paymentOption, err := bc.extractPaymentDetails(paymentReq)
	if err != nil {
		return nil, nil, &PaymentError{Message: fmt.Sprintf("Failed to extract payment details: %v", err)}
	}

	// Determine resource URL
	resourceURL := paymentReq.Resource.URL
	if resourceURL == "" {
		resourceURL = url
	}

	// Create signed payment payload
	paymentPayload, err := bc.createPaymentPayload(paymentOption, resourceURL, paymentReq.Resource.Description, paymentReq.Extensions)
	if err != nil {
		return nil, nil, paymentSignError(err)
	}

	// Retry with payment signature
	retryReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create retry request: %w", err)
	}
	retryReq.Header.Set("Content-Type", "application/json")
	retryReq.Header.Set("PAYMENT-SIGNATURE", paymentPayload)

	retryResp, err := bc.httpClient.Do(retryReq)
	if err != nil {
		return nil, nil, fmt.Errorf("paid request failed in transit, so the payment may have settled; check your wallet before retrying: %w", err)
	}
	defer retryResp.Body.Close()

	// Check for payment rejection
	if retryResp.StatusCode == http.StatusPaymentRequired {
		return nil, nil, &PaymentError{Message: "Payment was rejected. Check your wallet balance."}
	}

	endpoint := strings.TrimPrefix(url, bc.apiURL)

	// A slow job on the Base wallet rail: the gateway took the payment header
	// without settling and answers 202 { id, poll_url }. It settles on the first
	// completed poll, so the job is followed rather than reported as an error.
	if retryResp.StatusCode == http.StatusAccepted && !bc.isSolana() {
		submitBody, err := io.ReadAll(retryResp.Body)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to read response: %w", err)
		}
		return bc.pollAsyncJob(ctx, asyncJob{
			label:        "Generation",
			endpoint:     endpoint,
			submitBody:   submitBody,
			submitStatus: retryResp.StatusCode,
			pay:          &imagePayment{option: paymentOption, payload: paymentPayload},
			budget:       jobPollBudget,
			interval:     jobPollInterval,
		})
	}

	// Handle other errors
	if retryResp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(retryResp.Body)
		return nil, nil, &APIError{
			StatusCode: retryResp.StatusCode,
			Message:    paidFailureMessage(retryResp.Header, bodyBytes),
		}
	}

	// Read successful response
	respBytes, err := io.ReadAll(retryResp.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read response: %w", err)
	}

	bc.recordPaidCall(retryResp.Header, paymentOption.Amount, endpoint)

	return respBytes, retryResp.Header, nil
}

// recordSettledCost books one settled payment. It
// is the single place a settled wallet payment reaches the session total and the
// JSONL cost log; recordPaidCall gates it on the gateway's skip headers.
func (bc *baseClient) recordSettledCost(amount, endpoint string) {
	var costUSD float64
	if amount != "" {
		var amountMicro float64
		if _, err := fmt.Sscanf(amount, "%f", &amountMicro); err == nil {
			costUSD = amountMicro / 1_000_000
		}
	}

	bc.mu.Lock()
	bc.sessionCalls++
	if costUSD > 0 {
		bc.sessionTotalUSD += costUSD
	}
	bc.mu.Unlock()

	if bc.costLog != nil && costUSD > 0 {
		bc.costLog.Append(endpoint, costUSD)
	}
}

// resolvePollURL resolves a server-supplied relative poll_url against the API
// host. poll_url comes back as "/api/v1/...": apiURL already ends in "/api",
// so strip that once to avoid "/api/api/...".
func (bc *baseClient) resolvePollURL(u string) (string, error) {
	target, err := url.Parse(u)
	if err != nil {
		return "", fmt.Errorf("invalid polling URL")
	}
	base := bc.apiURL
	if !bc.isAPIKey() {
		base = strings.TrimSuffix(base, "/api")
	}
	gateway, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("invalid API gateway URL")
	}

	// An absolute poll_url has to prove it points at our own gateway before we
	// attach anything to it.
	//
	// Both rails, not just the account one. The API key is the obvious
	// credential, but PAYMENT-SIGNATURE is one too: image.go and video.go set
	// it on every poll, so a gateway answering with
	// poll_url: "https://attacker.example/job" collects a signed payment
	// authorization. That authorization pays whatever payTo the 402 named, and
	// nothing in this SDK pins payTo to BlockRun's treasury: the 402 is written
	// by whoever answered the submit. If that was BlockRun's gateway, a
	// collector can settle the authorization to BlockRun (charging the caller
	// for nothing) or burn its nonce so the caller's real settlement fails as a
	// replay. If the 402 itself was not BlockRun's, the payee is the
	// attacker's, and this origin check is not what stands in the way; the
	// bounded authorization window, the pinned chain and token, and
	// WithMaxCostPerCall limit that case. Guarding one rail and not the other,
	// in this one function, was the asymmetry worth closing.
	if target.IsAbs() || target.Host != "" {
		if target.User != nil || !sameOrigin(target, gateway) {
			return "", fmt.Errorf("refusing to send a payment credential to a different polling origin")
		}
		// Same origin, so the prefix still has to come off: an absolute
		// "https://api.blockrun.ai/api/v1/..." would otherwise reach the
		// account rail as /api/v1 and answer wrong_host, which is the exact
		// failure this function exists to prevent.
		if bc.isAPIKey() {
			return strings.TrimRight(base, "/") + normalizeAccountPath(target.EscapedPath()) + queryAndFragment(target), nil
		}
		return u, nil
	}

	if bc.isAPIKey() {
		return strings.TrimRight(base, "/") + normalizeAccountPath(u), nil
	}
	return base + u, nil
}

// sameOrigin compares scheme, host and port, defaulting the port from the
// scheme so "https://h" and "https://h:443" are one origin rather than two.
func sameOrigin(a, b *url.URL) bool {
	port := func(v *url.URL) string {
		if v.Port() != "" {
			return v.Port()
		}
		if strings.EqualFold(v.Scheme, "https") {
			return "443"
		}
		return "80"
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		port(a) == port(b)
}

// normalizeAccountPath drops the x402 gateway's "/api" mount and guarantees a
// single leading slash. poll_url is minted relative to blockrun.ai, which
// serves /api/v1/...; api.blockrun.ai serves the same route at /v1/... and
// answers /api/v1/... with wrong_host.
func normalizeAccountPath(p string) string {
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if p == "/api" {
		return "/"
	}
	return strings.TrimPrefix(p, "/api")
}

// queryAndFragment re-attaches the parts EscapedPath drops.
func queryAndFragment(u *url.URL) string {
	out := ""
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	if u.Fragment != "" {
		out += "#" + u.EscapedFragment()
	}
	return out
}
