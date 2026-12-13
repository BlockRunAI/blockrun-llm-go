package blockrun

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestChatCompletionStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify request
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("Expected path /v1/chat/completions, got %s", r.URL.Path)
		}
		if r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("Expected Accept: text/event-stream, got %s", r.Header.Get("Accept"))
		}

		var reqBody map[string]any
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			t.Fatalf("Failed to decode request body: %v", err)
		}
		if reqBody["stream"] != true {
			t.Errorf("Expected stream=true in request body, got %v", reqBody["stream"])
		}

		// Write SSE response
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("ResponseWriter does not support Flusher")
		}

		chunks := []string{
			`data: {"id":"1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello"}}]}`,
			``,
			`data: {"id":"1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"content":" world"}}]}`,
			``,
			`data: [DONE]`,
		}

		for _, chunk := range chunks {
			fmt.Fprintf(w, "%s\n", chunk)
			flusher.Flush()
		}
	}))
	defer server.Close()

	client, err := NewLLMClient(testPrivateKey, WithAPIURL(server.URL))
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	messages := []ChatMessage{
		{Role: "user", Content: "Say hello"},
	}

	stream, err := client.ChatCompletionStream(context.Background(), "gpt-4o", messages, nil)
	if err != nil {
		t.Fatalf("Failed to create stream: %v", err)
	}
	defer stream.Close()

	// Read first chunk
	chunk1, err := stream.Next()
	if err != nil {
		t.Fatalf("Failed to read first chunk: %v", err)
	}
	if chunk1 == nil {
		t.Fatal("Expected first chunk, got nil")
	}
	if chunk1.ID != "1" {
		t.Errorf("Expected chunk ID '1', got '%s'", chunk1.ID)
	}
	if len(chunk1.Choices) != 1 {
		t.Fatalf("Expected 1 choice, got %d", len(chunk1.Choices))
	}
	if chunk1.Choices[0].Delta.Role != "assistant" {
		t.Errorf("Expected role 'assistant', got '%s'", chunk1.Choices[0].Delta.Role)
	}
	if chunk1.Choices[0].Delta.Content != "Hello" {
		t.Errorf("Expected content 'Hello', got '%s'", chunk1.Choices[0].Delta.Content)
	}

	// Read second chunk
	chunk2, err := stream.Next()
	if err != nil {
		t.Fatalf("Failed to read second chunk: %v", err)
	}
	if chunk2 == nil {
		t.Fatal("Expected second chunk, got nil")
	}
	if chunk2.Choices[0].Delta.Content != " world" {
		t.Errorf("Expected content ' world', got '%s'", chunk2.Choices[0].Delta.Content)
	}

	// Read DONE
	chunk3, err := stream.Next()
	if err != nil {
		t.Fatalf("Unexpected error after DONE: %v", err)
	}
	if chunk3 != nil {
		t.Error("Expected nil chunk after DONE")
	}

	// Subsequent calls should also return nil, nil
	chunk4, err := stream.Next()
	if err != nil {
		t.Fatalf("Unexpected error on post-DONE call: %v", err)
	}
	if chunk4 != nil {
		t.Error("Expected nil chunk on post-DONE call")
	}
}

func TestChatCompletionStreamClose(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("ResponseWriter does not support Flusher")
		}

		fmt.Fprintf(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hi\"}}]}\n\n")
		flusher.Flush()

		fmt.Fprintf(w, "data: [DONE]\n")
		flusher.Flush()
	}))
	defer server.Close()

	client, err := NewLLMClient(testPrivateKey, WithAPIURL(server.URL))
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	messages := []ChatMessage{
		{Role: "user", Content: "Hi"},
	}

	stream, err := client.ChatCompletionStream(context.Background(), "gpt-4o", messages, nil)
	if err != nil {
		t.Fatalf("Failed to create stream: %v", err)
	}

	// Close without reading all chunks
	if err := stream.Close(); err != nil {
		t.Fatalf("Failed to close stream: %v", err)
	}

	// After close, Next should return nil, nil (done is set)
	chunk, err := stream.Next()
	if err != nil {
		t.Fatalf("Unexpected error after close: %v", err)
	}
	if chunk != nil {
		t.Error("Expected nil chunk after close")
	}
}

func TestChatCompletionStreamValidation(t *testing.T) {
	client, err := NewLLMClient(testPrivateKey)
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	// Empty model
	_, err = client.ChatCompletionStream(context.Background(), "", []ChatMessage{{Role: "user", Content: "hi"}}, nil)
	if err == nil {
		t.Error("Expected error for empty model")
	}
	if _, ok := err.(*ValidationError); !ok {
		t.Errorf("Expected ValidationError, got %T", err)
	}

	// Empty messages
	_, err = client.ChatCompletionStream(context.Background(), "gpt-4o", nil, nil)
	if err == nil {
		t.Error("Expected error for nil messages")
	}
	if _, ok := err.(*ValidationError); !ok {
		t.Errorf("Expected ValidationError, got %T", err)
	}

	// Empty messages slice
	_, err = client.ChatCompletionStream(context.Background(), "gpt-4o", []ChatMessage{}, nil)
	if err == nil {
		t.Error("Expected error for empty messages")
	}
	if _, ok := err.(*ValidationError); !ok {
		t.Errorf("Expected ValidationError, got %T", err)
	}
}

func TestChatCompletionStreamWithFinishReason(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("ResponseWriter does not support Flusher")
		}

		fmt.Fprintf(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Done\"}, \"finish_reason\":\"stop\"}]}\n\n")
		flusher.Flush()

		fmt.Fprintf(w, "data: [DONE]\n")
		flusher.Flush()
	}))
	defer server.Close()

	client, err := NewLLMClient(testPrivateKey, WithAPIURL(server.URL))
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	stream, err := client.ChatCompletionStream(context.Background(), "gpt-4o", []ChatMessage{{Role: "user", Content: "test"}}, nil)
	if err != nil {
		t.Fatalf("Failed to create stream: %v", err)
	}
	defer stream.Close()

	chunk, err := stream.Next()
	if err != nil {
		t.Fatalf("Failed to read chunk: %v", err)
	}

	if chunk.Choices[0].FinishReason != "stop" {
		t.Errorf("Expected finish_reason 'stop', got '%s'", chunk.Choices[0].FinishReason)
	}
}

func TestChatCompletionStreamCollectContent(t *testing.T) {
	// Test collecting full content from a stream
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("ResponseWriter does not support Flusher")
		}

		parts := []string{"The ", "quick ", "brown ", "fox"}
		for _, part := range parts {
			fmt.Fprintf(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"%s\"}}]}\n\n", part)
			flusher.Flush()
		}
		fmt.Fprintf(w, "data: [DONE]\n")
		flusher.Flush()
	}))
	defer server.Close()

	client, err := NewLLMClient(testPrivateKey, WithAPIURL(server.URL))
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	stream, err := client.ChatCompletionStream(context.Background(), "gpt-4o", []ChatMessage{{Role: "user", Content: "test"}}, nil)
	if err != nil {
		t.Fatalf("Failed to create stream: %v", err)
	}
	defer stream.Close()

	var fullContent string
	for {
		chunk, err := stream.Next()
		if err != nil {
			t.Fatalf("Error reading stream: %v", err)
		}
		if chunk == nil {
			break
		}
		if len(chunk.Choices) > 0 {
			fullContent += chunk.Choices[0].Delta.Content
		}
	}

	expected := "The quick brown fox"
	if fullContent != expected {
		t.Errorf("Expected collected content '%s', got '%s'", expected, fullContent)
	}
}

func TestChatCompletionStreamLargeChunk(t *testing.T) {
	const size = 100 * 1024
	content := strings.Repeat("x", size)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"%s\"}}]}\n\n", content)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	client, err := NewLLMClient(testPrivateKey, WithAPIURL(server.URL))
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}
	stream, err := client.ChatCompletionStream(context.Background(), "gpt-4o", []ChatMessage{{Role: "user", Content: "test"}}, nil)
	if err != nil {
		t.Fatalf("Failed to create stream: %v", err)
	}
	defer stream.Close()

	chunk, err := stream.Next()
	if err != nil {
		t.Fatalf("Failed to read large chunk: %v", err)
	}
	if chunk == nil || len(chunk.Choices) != 1 {
		t.Fatalf("Expected one choice in large chunk, got %+v", chunk)
	}
	got := chunk.Choices[0].Delta.Content
	if len(got) != size {
		t.Fatalf("Expected %d bytes of content, got %d", size, len(got))
	}
	if got != content {
		t.Error("Large chunk content was corrupted")
	}
	if end, err := stream.Next(); err != nil || end != nil {
		t.Fatalf("Expected stream end after large chunk, got chunk=%+v err=%v", end, err)
	}
}

func TestChatCompletionStreamDataWithoutSpace(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "data:{\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hi\"}}]}\n\n")
		fmt.Fprint(w, "data:[DONE]\n\n")
	}))
	defer server.Close()

	client, err := NewLLMClient(testPrivateKey, WithAPIURL(server.URL))
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}
	stream, err := client.ChatCompletionStream(context.Background(), "gpt-4o", []ChatMessage{{Role: "user", Content: "test"}}, nil)
	if err != nil {
		t.Fatalf("Failed to create stream: %v", err)
	}
	defer stream.Close()

	chunk, err := stream.Next()
	if err != nil {
		t.Fatalf("Failed to read chunk: %v", err)
	}
	if chunk == nil || chunk.ID != "1" {
		t.Fatalf("Expected chunk with ID 1, got %+v", chunk)
	}
	if len(chunk.Choices) != 1 || chunk.Choices[0].Delta.Content != "Hi" {
		t.Fatalf("Expected content Hi, got %+v", chunk.Choices)
	}
	if end, err := stream.Next(); err != nil || end != nil {
		t.Fatalf("Expected stream end at data:[DONE], got chunk=%+v err=%v", end, err)
	}
}

func TestChatCompletionStreamToolCallDelta(t *testing.T) {
	frames := []string{
		`data: {"id":"c1","object":"chat.completion.chunk","model":"openai/gpt-5.2","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":""}}]}}]}`,
		`data: {"id":"c1","object":"chat.completion.chunk","model":"openai/gpt-5.2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]}}]}`,
		`data: {"id":"c1","object":"chat.completion.chunk","model":"openai/gpt-5.2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Paris\"}"}}]}}]}`,
		`data: {"id":"c1","object":"chat.completion.chunk","model":"openai/gpt-5.2","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}
	stream := openTestStream(t, strings.Join(frames, "\n\n")+"\n")
	defer stream.Close()

	var args string
	var sawName bool
	for {
		chunk, err := stream.Next()
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if chunk == nil {
			break
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		if choice.FinishReason == "tool_calls" && len(choice.Delta.ToolCalls) != 0 {
			t.Fatalf("finish frame should not invent tool calls: %+v", choice.Delta.ToolCalls)
		}
		for _, call := range choice.Delta.ToolCalls {
			if call.Index != 0 {
				t.Fatalf("tool call index = %d, want 0", call.Index)
			}
			if call.ID == "call_1" {
				sawName = call.Function != nil && call.Function.Name == "get_weather"
			}
			if call.Function != nil {
				args += call.Function.Arguments
			}
		}
	}
	if !sawName {
		t.Fatal("streaming tool call name was dropped")
	}
	if args != `{"city":"Paris"}` {
		t.Fatalf("assembled arguments = %q", args)
	}
}

func TestChatCompletionStreamGatewayErrorFrame(t *testing.T) {
	const solMessage = "The upstream provider failed before completing the response."
	sol := `data: {"id":"error-1","object":"chat.completion.chunk","created":1764720000,"model":"error","error":{"message":"` + solMessage + `","type":"server_error","param":null,"code":"upstream_error"},"choices":[{"index":0,"delta":{"content":"\n\n[Error: ` + solMessage + ` (code: upstream_error)]"},"finish_reason":"stop"}]}`
	legacy := `data: {"id":"error-1","object":"chat.completion.chunk","created":1764720000,"model":"error","choices":[{"index":0,"delta":{"content":"\n\n[Error: stream stalled: no token for 120s]"},"finish_reason":"stop"}]}`
	settle := `data: {"id":"error-1","object":"chat.completion.chunk","model":"error","error":{"message":"Payment settlement failed; nothing was charged.","type":"payment_error","code":"settlement_failed"},"choices":[{"index":0,"delta":{"content":"\n\n[Error: Payment settlement failed; nothing was charged.]"},"finish_reason":"stop"}]}`

	t.Run("solana error object", func(t *testing.T) {
		stream := openTestStream(t, sol+"\n\ndata: [DONE]\n")
		defer stream.Close()
		chunk, err := stream.Next()
		if chunk != nil {
			t.Fatalf("failure frame returned as content: %+v", chunk.Choices)
		}
		failure, ok := err.(*StreamError)
		if !ok {
			t.Fatalf("got %T (%v), want *StreamError", err, err)
		}
		if failure.StatusCode != http.StatusOK || failure.Code != "upstream_error" || failure.ErrorType != "server_error" || failure.Message != solMessage {
			t.Fatalf("unexpected stream error: %+v", failure)
		}
	})

	t.Run("legacy model error", func(t *testing.T) {
		stream := openTestStream(t, legacy+"\n\ndata: [DONE]\n")
		defer stream.Close()
		chunk, err := stream.Next()
		if chunk != nil {
			t.Fatalf("legacy failure returned as content %q", chunk.Choices[0].Delta.Content)
		}
		failure, ok := err.(*StreamError)
		if !ok {
			t.Fatalf("got %T (%v), want *StreamError", err, err)
		}
		if failure.Message != "stream stalled: no token for 120s" {
			t.Fatalf("message = %q", failure.Message)
		}
	})

	t.Run("settlement failed", func(t *testing.T) {
		stream := openTestStream(t, settle+"\n\ndata: [DONE]\n")
		defer stream.Close()
		_, err := stream.Next()
		failure, ok := err.(*StreamError)
		if !ok {
			t.Fatalf("got %T (%v), want *StreamError", err, err)
		}
		if failure.Code != "settlement_failed" {
			t.Fatalf("code = %q", failure.Code)
		}
	})
}

// Upstream providers relayed through the gateway do not all send code as a
// string: a numeric code (or a non-string message) must still end the stream,
// not fall through as assistant content.
func TestChatCompletionStreamErrorObjectNonStringFields(t *testing.T) {
	cases := []struct {
		name, frame, wantCode, wantMessage string
	}{
		{
			name:        "numeric code",
			frame:       `data: {"id":"e","object":"chat.completion.chunk","model":"gpt-4o","error":{"message":"Rate limited upstream.","type":"rate_limit_error","code":429},"choices":[]}`,
			wantCode:    "429",
			wantMessage: "Rate limited upstream.",
		},
		{
			name:        "null code",
			frame:       `data: {"id":"e","object":"chat.completion.chunk","model":"gpt-4o","error":{"message":"Upstream failed.","type":"server_error","code":null},"choices":[]}`,
			wantCode:    "",
			wantMessage: "Upstream failed.",
		},
		{
			name:        "non-string message",
			frame:       `data: {"id":"e","object":"chat.completion.chunk","model":"gpt-4o","error":{"message":{"detail":"x"},"code":"upstream_error"},"choices":[{"index":0,"delta":{"content":"[Error: upstream broke]"}}]}`,
			wantCode:    "upstream_error",
			wantMessage: "upstream broke",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stream := openTestStream(t, tc.frame+"\n\ndata: [DONE]\n")
			defer stream.Close()
			chunk, err := stream.Next()
			if chunk != nil {
				t.Fatalf("failure frame returned as content: %+v", chunk)
			}
			failure, ok := err.(*StreamError)
			if !ok {
				t.Fatalf("got %T (%v), want *StreamError", err, err)
			}
			if failure.Code != tc.wantCode || failure.Message != tc.wantMessage {
				t.Fatalf("unexpected stream error: %+v", failure)
			}
		})
	}
}

func TestChatCompletionStreamModelMayWriteErrorText(t *testing.T) {
	body := "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"[Error: not a gateway failure]\"}}]}\n\ndata: [DONE]\n"
	stream := openTestStream(t, body)
	defer stream.Close()
	chunk, err := stream.Next()
	if err != nil {
		t.Fatalf("model text was treated as a gateway failure: %v", err)
	}
	if chunk == nil || chunk.Choices[0].Delta.Content != "[Error: not a gateway failure]" {
		t.Fatalf("chunk = %+v", chunk)
	}
}

func openTestStream(t *testing.T, body string) *Stream {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)

	client, err := NewLLMClient(testPrivateKey, WithAPIURL(server.URL))
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}
	stream, err := client.ChatCompletionStream(context.Background(), "gpt-4o", []ChatMessage{{Role: "user", Content: "test"}}, nil)
	if err != nil {
		t.Fatalf("Failed to create stream: %v", err)
	}
	return stream
}
