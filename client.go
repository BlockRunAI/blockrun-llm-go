package blockrun

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultAPIURL is the default BlockRun API endpoint.
	DefaultAPIURL = "https://blockrun.ai/api"

	// DefaultMaxTokens is the default max tokens for chat completions.
	DefaultMaxTokens = 1024

	// DefaultTimeout is the default HTTP timeout for chat completions.
	//
	// Reasoning models (opus-4.8, deepseek-v4-pro) routinely take 200-300s+,
	// so the old 60s default cut off non-streaming calls. Override via the
	// BLOCKRUN_CHAT_TIMEOUT env var (integer seconds). Mirrors blockrun-llm 1.4.7.
	DefaultTimeout = 600 * time.Second
)

// defaultTimeout returns the default chat HTTP timeout. It reads the
// BLOCKRUN_CHAT_TIMEOUT environment variable (integer seconds) and falls back
// to DefaultTimeout (600s) when unset or invalid. A per-call/per-client
// override via WithTimeout still wins, since options are applied after this.
func defaultTimeout() time.Duration {
	if v := os.Getenv("BLOCKRUN_CHAT_TIMEOUT"); v != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}
	return DefaultTimeout
}

// LLMClient is the BlockRun LLM gateway client.
//
// SECURITY: Your private key is used ONLY for local EIP-712 signing.
// The key NEVER leaves your machine - only signatures are transmitted.
type LLMClient struct {
	*baseClient
}

// Spending represents session spending information.
type Spending struct {
	TotalUSD float64
	Calls    int
}

// ClientOption is a function that configures an LLMClient.
type ClientOption func(*LLMClient)

// WithAPIURL sets a custom API URL.
func WithAPIURL(url string) ClientOption {
	return func(c *LLMClient) {
		c.apiURL = strings.TrimSuffix(url, "/")
	}
}

// WithTimeout sets the HTTP timeout.
func WithTimeout(timeout time.Duration) ClientOption {
	return func(c *LLMClient) {
		c.httpClient.Timeout = timeout
	}
}

// WithHTTPClient sets a custom HTTP client.
//
// The client keeps its own copy, so later changes to the one passed in do not
// reach it (WithTimeout changes the copy, not yours); the Transport and Jar are
// shared. The copy's CheckRedirect is the SDK's redirect rule composed in
// front of yours: a request carrying a payment credential (PAYMENT-SIGNATURE or
// the API key) is followed only on its own origin and never by a 301, 302 or
// 303 on a POST, and such a redirect fails with *RedirectRefusedError before
// your CheckRedirect runs. Every redirect the rule allows then goes to your
// CheckRedirect, or to net/http's limit of 10 if you set none. Your
// CheckRedirect can refuse more; it cannot loosen the rule.
func WithHTTPClient(client *http.Client) ClientOption {
	return func(c *LLMClient) {
		c.setHTTPClient(client)
	}
}

// WithCache enables or disables local response caching with per-endpoint TTL.
// Cached endpoints: /v1/pm/ (30m), /v1/search (15m).
// Chat and image endpoints are never cached.
func WithCache(enabled bool) ClientOption {
	return func(c *LLMClient) {
		if enabled {
			c.cache = NewCache()
		} else {
			c.cache = nil
		}
	}
}

// NewLLMClient creates a new BlockRun LLM client.
//
// If privateKey is empty, it will be read from the BLOCKRUN_WALLET_KEY or
// BASE_CHAIN_WALLET_KEY environment variable.
//
// SECURITY: Your private key is used ONLY for local EIP-712 signing.
// The key NEVER leaves your machine - only signatures are transmitted.
func NewLLMClient(privateKey string, opts ...ClientOption) (*LLMClient, error) {
	bc, err := newBaseClient(privateKey, "", defaultTimeout())
	if err != nil {
		return nil, err
	}

	client := &LLMClient{baseClient: bc}

	// Apply options
	for _, opt := range opts {
		opt(client)
	}

	// Check for custom API URL in environment (after options so user-set URLs win)
	bc.checkEnvAPIURL()

	return client, nil
}

// Chat sends a simple 1-line chat request.
//
// This is a convenience method that wraps ChatCompletion for simple use cases.
func (c *LLMClient) Chat(ctx context.Context, model, prompt string) (string, error) {
	return c.ChatWithSystem(ctx, model, prompt, "")
}

// ChatWithSystem sends a chat request with an optional system prompt.
func (c *LLMClient) ChatWithSystem(ctx context.Context, model, prompt, system string) (string, error) {
	messages := []ChatMessage{}

	if system != "" {
		messages = append(messages, ChatMessage{Role: "system", Content: system})
	}
	messages = append(messages, ChatMessage{Role: "user", Content: prompt})

	resp, err := c.ChatCompletion(ctx, model, messages, nil)
	if err != nil {
		return "", err
	}
	return firstChoiceContent(resp)
}

// firstChoiceContent returns the first choice's text, or an error when the
// gateway answered with no choices.
func firstChoiceContent(resp *ChatResponse) (string, error) {
	if len(resp.Choices) == 0 {
		return "", &APIError{Message: "No choices in response"}
	}
	return resp.Choices[0].Message.Content, nil
}

// ChatCompletion sends a full chat completion request (OpenAI-compatible).
func (c *LLMClient) ChatCompletion(ctx context.Context, model string, messages []ChatMessage, opts *ChatCompletionOptions) (*ChatResponse, error) {
	resp, _, err := c.chatCompletionHeaders(ctx, model, messages, opts)
	return resp, err
}

// chatCompletionHeaders is ChatCompletion plus the final HTTP response
// headers, which carry the gateway's reroute metadata (X-Served-Model,
// X-Fallback-Model). Headers are nil when the response came from the cache.
func (c *LLMClient) chatCompletionHeaders(ctx context.Context, model string, messages []ChatMessage, opts *ChatCompletionOptions) (*ChatResponse, http.Header, error) {
	// Validate inputs
	if model == "" {
		return nil, nil, &ValidationError{Field: "model", Message: "Model is required"}
	}
	if len(messages) == 0 {
		return nil, nil, &ValidationError{Field: "messages", Message: "At least one message is required"}
	}

	// Build request body
	body := map[string]any{
		"model":    model,
		"messages": messages,
	}

	applyChatOptions(body, opts)

	// Make request with payment handling
	respBytes, headers, err := c.doRequestHeaders(ctx, "/v1/chat/completions", body)
	if err != nil {
		return nil, nil, err
	}

	var chatResp ChatResponse
	if err := json.Unmarshal(respBytes, &chatResp); err != nil {
		return nil, nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &chatResp, headers, nil
}

// applyChatOptions writes the chat options into a request body. Chat and streamed
// chat share it, so an option cannot reach one and miss the other.
func applyChatOptions(body map[string]any, opts *ChatCompletionOptions) {
	maxTokens := DefaultMaxTokens
	if opts != nil {
		if opts.MaxTokens > 0 {
			maxTokens = opts.MaxTokens
		}
		if opts.Temperature > 0 {
			body["temperature"] = opts.Temperature
		}
		if opts.TopP > 0 {
			body["top_p"] = opts.TopP
		}
		// Handle xAI Live Search parameters
		if opts.SearchParameters != nil {
			body["search_parameters"] = opts.SearchParameters
		} else if opts.Search {
			// Simple shortcut: Search=true enables live search with defaults
			body["search_parameters"] = map[string]string{"mode": "on"}
		}
		// Handle tool/function calling
		if opts.Tools != nil {
			body["tools"] = opts.Tools
		}
		if opts.ToolChoice != nil {
			body["tool_choice"] = opts.ToolChoice
		}
		// OpenAI-compatible response shaping (honored by the gateway across providers)
		if opts.ResponseFormat != nil {
			body["response_format"] = opts.ResponseFormat
		}
		if opts.Stop != nil {
			body["stop"] = opts.Stop
		}
		if opts.ReasoningEffort != "" {
			body["reasoning_effort"] = string(opts.ReasoningEffort)
		}
	}
	body["max_tokens"] = maxTokens
}

// GetCostSummary returns an aggregate summary of all costs logged to the persistent JSONL file.
func (c *LLMClient) GetCostSummary() (*CostSummary, error) {
	return c.costLog.Summary()
}

// ListModels returns the list of available models with pricing.
func (c *LLMClient) ListModels(ctx context.Context) ([]Model, error) {
	respBytes, err := c.doGet(ctx, "/v1/models")
	if err != nil {
		return nil, fmt.Errorf("failed to list models: %w", err)
	}

	var result struct {
		Data []Model `json:"data"`
	}
	if err := json.Unmarshal(respBytes, &result); err != nil {
		return nil, fmt.Errorf("failed to decode models response: %w", err)
	}

	return result.Data, nil
}

// ListImageModels returns the list of available image models with pricing.
func (c *LLMClient) ListImageModels(ctx context.Context) ([]ImageModel, error) {
	respBytes, err := c.doGet(ctx, "/v1/images/models")
	if err != nil {
		return nil, fmt.Errorf("failed to list image models: %w", err)
	}

	var result struct {
		Data []ImageModel `json:"data"`
	}
	if err := json.Unmarshal(respBytes, &result); err != nil {
		return nil, fmt.Errorf("failed to decode image models response: %w", err)
	}

	return result.Data, nil
}

// ListAllModels returns a unified list of all available models (LLM and image).
func (c *LLMClient) ListAllModels(ctx context.Context) ([]AllModel, error) {
	// Get LLM models
	llmModels, err := c.ListModels(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list LLM models: %w", err)
	}

	// Get image models
	imageModels, err := c.ListImageModels(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list image models: %w", err)
	}

	// Combine into unified list
	allModels := make([]AllModel, 0, len(llmModels)+len(imageModels))

	for _, m := range llmModels {
		allModels = append(allModels, AllModel{
			ID:           m.ID,
			Name:         m.Name,
			Provider:     m.Provider,
			Type:         "llm",
			InputPrice:   m.InputPrice,
			OutputPrice:  m.OutputPrice,
			ContextLimit: m.ContextLimit,
		})
	}

	for _, m := range imageModels {
		allModels = append(allModels, AllModel{
			ID:             m.ID,
			Name:           m.Name,
			Provider:       m.Provider,
			Type:           "image",
			PricePerImage:  m.PricePerImage,
			SupportedSizes: m.SupportedSizes,
		})
	}

	return allModels, nil
}
