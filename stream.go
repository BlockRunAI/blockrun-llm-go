package blockrun

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ChatCompletionChunk represents a single SSE chunk from a streaming response.
type ChatCompletionChunk struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Created int64         `json:"created"`
	Model   string        `json:"model"`
	Choices []ChunkChoice `json:"choices"`
}

// ChunkChoice represents a single choice within a streaming chunk.
type ChunkChoice struct {
	Index        int        `json:"index"`
	Delta        ChunkDelta `json:"delta"`
	FinishReason string     `json:"finish_reason,omitempty"`
}

// ChunkDelta represents the incremental content in a streaming chunk.
type ChunkDelta struct {
	Role      string          `json:"role,omitempty"`
	Content   string          `json:"content,omitempty"`
	ToolCalls []ChunkToolCall `json:"tool_calls,omitempty"`
}

// ChunkToolCall is one incremental tool call inside a streaming delta.
// Index is the call's position. Later deltas may carry only Index and a
// fragment of Function.Arguments.
type ChunkToolCall struct {
	Index    int               `json:"index"`
	ID       string            `json:"id,omitempty"`
	Type     string            `json:"type,omitempty"`
	Function *ToolCallFunction `json:"function,omitempty"`
}

// maxSSELineBytes bounds a single SSE data line. Tool-call arguments and
// generated text can exceed bufio.Scanner's 64 KiB default.
const maxSSELineBytes = 4 * 1024 * 1024

func newSSEScanner(r io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), maxSSELineBytes)
	return scanner
}

// Stream reads SSE chunks from an active connection.
type Stream struct {
	scanner *bufio.Scanner
	body    io.ReadCloser
	done    bool
}

// Next returns the next chunk. It returns nil, nil when the stream is complete.
// A gateway failure frame is returned as *StreamError and ends the stream.
func (s *Stream) Next() (*ChatCompletionChunk, error) {
	if s.done {
		return nil, nil
	}

	for s.scanner.Scan() {
		line := s.scanner.Text()

		// Skip empty lines
		if line == "" {
			continue
		}

		// SSE allows the value to follow the colon with or without one space.
		if !strings.HasPrefix(line, "data:") {
			continue
		}

		data := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")

		// Check for stream termination
		if data == "[DONE]" {
			s.done = true
			return nil, nil
		}

		// Unmarshal the JSON chunk. error is read separately so a failure
		// frame is not returned as assistant content.
		var parsed struct {
			ChatCompletionChunk
			Error json.RawMessage `json:"error,omitempty"`
		}
		if err := json.Unmarshal([]byte(data), &parsed); err != nil {
			return nil, fmt.Errorf("failed to unmarshal chunk: %w", err)
		}
		if failure := streamFailure(&parsed.ChatCompletionChunk, parsed.Error); failure != nil {
			s.done = true
			return nil, failure
		}

		return &parsed.ChatCompletionChunk, nil
	}

	if err := s.scanner.Err(); err != nil {
		return nil, fmt.Errorf("scanner error: %w", err)
	}

	// Scanner exhausted without [DONE]
	s.done = true
	return nil, nil
}

// streamFailure reports a gateway failure frame. A model is never named
// "error", and an OpenAI error object is never a successful chunk. The
// "[Error:" text on its own is not a marker: a model may write it.
func streamFailure(chunk *ChatCompletionChunk, rawErr json.RawMessage) *StreamError {
	if msg, code, errorType, ok := decodeStreamError(rawErr, chunk); ok {
		return &StreamError{
			StatusCode: http.StatusOK,
			Message:    msg,
			Code:       code,
			ErrorType:  errorType,
		}
	}
	if chunk.Model == "error" {
		msg := failureFrameText(chunk)
		if msg == "" {
			msg = "The stream failed"
		}
		return &StreamError{StatusCode: http.StatusOK, Message: msg}
	}
	return nil
}

func decodeStreamError(rawErr json.RawMessage, chunk *ChatCompletionChunk) (message, code, errorType string, ok bool) {
	trimmed := bytes.TrimSpace(rawErr)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", "", "", false
	}
	if trimmed[0] == '"' {
		var msg string
		if err := json.Unmarshal(trimmed, &msg); err != nil {
			return "", "", "", false
		}
		msg = strings.TrimSpace(msg)
		if msg == "" {
			return "", "", "", false
		}
		return msg, "", "", true
	}
	if trimmed[0] != '{' {
		return "", "", "", false
	}
	// The fields are read raw: providers relayed through the gateway do not
	// all send strings (a numeric code is common), and a field that fails to
	// decode must not turn a failure frame back into assistant content.
	var body struct {
		Message json.RawMessage `json:"message"`
		Type    json.RawMessage `json:"type"`
		Code    json.RawMessage `json:"code"`
	}
	if err := json.Unmarshal(trimmed, &body); err != nil {
		return "", "", "", false
	}
	msg := strings.TrimSpace(jsonScalarText(body.Message))
	if msg == "" {
		msg = failureFrameText(chunk)
	}
	if msg == "" {
		msg = "The stream failed"
	}
	return msg, jsonScalarText(body.Code), jsonScalarText(body.Type), true
}

// jsonScalarText renders a JSON string or number as text. null, objects,
// arrays and booleans give "".
func jsonScalarText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	switch {
	case trimmed[0] == '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return ""
		}
		return s
	case trimmed[0] == '-' || (trimmed[0] >= '0' && trimmed[0] <= '9'):
		var n json.Number
		if err := json.Unmarshal(trimmed, &n); err != nil {
			return ""
		}
		return n.String()
	default:
		return ""
	}
}

func failureFrameText(chunk *ChatCompletionChunk) string {
	if chunk == nil || len(chunk.Choices) == 0 {
		return ""
	}
	text := strings.TrimSpace(chunk.Choices[0].Delta.Content)
	const prefix = "[Error:"
	if strings.HasPrefix(text, prefix) && strings.HasSuffix(text, "]") {
		text = strings.TrimSpace(text[len(prefix) : len(text)-1])
	}
	return text
}

// Close closes the underlying connection.
func (s *Stream) Close() error {
	s.done = true
	return s.body.Close()
}

// ChatCompletionStream sends a streaming chat completion request and returns a Stream.
//
// The caller must call Stream.Close() when done reading to release the connection.
func (c *LLMClient) ChatCompletionStream(ctx context.Context, model string, messages []ChatMessage, opts *ChatCompletionOptions) (*Stream, error) {
	// Validate inputs
	if model == "" {
		return nil, &ValidationError{Field: "model", Message: "Model is required"}
	}
	if len(messages) == 0 {
		return nil, &ValidationError{Field: "messages", Message: "At least one message is required"}
	}

	// Build request body
	body := map[string]any{
		"model":    model,
		"messages": messages,
		"stream":   true,
	}

	applyChatOptions(body, opts)

	url := c.apiURL + "/v1/chat/completions"

	jsonBody, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("failed to encode request body: %w", err)
	}

	// First attempt
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(jsonBody))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	c.applyAuth(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}

	// Handle 402 Payment Required
	if resp.StatusCode == http.StatusPaymentRequired {
		defer resp.Body.Close()
		if c.isAPIKey() {
			refusal, _ := io.ReadAll(resp.Body)
			return nil, apiKeyPaymentError(refusal)
		}
		return c.handleStreamPaymentAndRetry(ctx, url, jsonBody, resp)
	}

	// Handle other errors
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, &APIError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("API error: %s", string(bodyBytes)),
		}
	}

	return &Stream{
		scanner: newSSEScanner(resp.Body),
		body:    resp.Body,
	}, nil
}

// handleStreamPaymentAndRetry handles a 402 response for streaming requests.
func (c *LLMClient) handleStreamPaymentAndRetry(ctx context.Context, url string, jsonBody []byte, resp *http.Response) (*Stream, error) {
	// Payment requirements: the header if the gateway sent one, else the body.
	respBody, _ := io.ReadAll(resp.Body)
	paymentHeader := paymentRequirementsFrom(resp.Header.Get("payment-required"), respBody)
	if paymentHeader == "" {
		return nil, &PaymentError{Message: "402 response but no payment requirements found"}
	}

	// Parse payment requirements
	paymentReq, err := ParsePaymentRequired(paymentHeader)
	if err != nil {
		return nil, &PaymentError{Message: fmt.Sprintf("Failed to parse payment requirements: %v", err)}
	}

	// Extract the option this client's chain can sign
	paymentOption, err := c.extractPaymentDetails(paymentReq)
	if err != nil {
		return nil, &PaymentError{Message: fmt.Sprintf("Failed to extract payment details: %v", err)}
	}

	// Determine resource URL
	resourceURL := paymentReq.Resource.URL
	if resourceURL == "" {
		resourceURL = url
	}

	// Create signed payment payload
	paymentPayload, err := c.createPaymentPayload(paymentOption, resourceURL, paymentReq.Resource.Description, paymentReq.Extensions)
	if err != nil {
		return nil, paymentSignError(err)
	}

	// Retry with payment signature
	retryReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(jsonBody))
	if err != nil {
		return nil, fmt.Errorf("failed to create retry request: %w", err)
	}
	retryReq.Header.Set("Content-Type", "application/json")
	retryReq.Header.Set("Accept", "text/event-stream")
	retryReq.Header.Set("PAYMENT-SIGNATURE", paymentPayload)

	retryResp, err := c.httpClient.Do(retryReq)
	if err != nil {
		return nil, fmt.Errorf("paid request failed in transit, so the payment may have settled; check your wallet before retrying: %w", err)
	}

	// Check for payment rejection
	if retryResp.StatusCode == http.StatusPaymentRequired {
		retryResp.Body.Close()
		return nil, &PaymentError{Message: "Payment was rejected. Check your wallet balance."}
	}

	// Handle other errors
	if retryResp.StatusCode != http.StatusOK {
		defer retryResp.Body.Close()
		bodyBytes, _ := io.ReadAll(retryResp.Body)
		return nil, &APIError{
			StatusCode: retryResp.StatusCode,
			Message:    paidFailureMessage(retryResp.Header, bodyBytes),
		}
	}

	c.recordPaidCall(retryResp.Header, paymentOption.Amount, strings.TrimPrefix(url, c.apiURL))

	return &Stream{
		scanner: newSSEScanner(retryResp.Body),
		body:    retryResp.Body,
	}, nil
}
