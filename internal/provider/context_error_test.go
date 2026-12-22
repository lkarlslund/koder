package provider

import "testing"

func TestIsContextWindowExceeded(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "openai code", err: &APIError{StatusCode: 400, Body: `{"error":{"code":"context_length_exceeded"}}`}, want: true},
		{name: "compatible wording", err: &APIError{StatusCode: 422, Body: `maximum context length is 32768 tokens`}, want: true},
		{name: "unrelated bad request", err: &APIError{StatusCode: 400, Body: `unknown field`}, want: false},
		{name: "server failure", err: &APIError{StatusCode: 500, Body: `context window`}, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := IsContextWindowExceeded(test.err); got != test.want {
				t.Fatalf("IsContextWindowExceeded() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestContextOverflowTokens(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name           string
		body           string
		prompt, window int
		ok             bool
	}{
		{name: "quench6k", body: `{"error":{"code":"context_length_exceeded","message":"prompt of 381583 tokens exceeds the context of 262144 tokens"}}`, prompt: 381583, window: 262144, ok: true},
		{name: "llama.cpp", body: `{"error":{"code":400,"message":"request (300000 tokens) exceeds the available context size (262144 tokens), try increasing it","type":"exceed_context_size_error"}}`, prompt: 300000, window: 262144, ok: true},
		{name: "openai", body: `{"error":{"message":"This model's maximum context length is 128000 tokens. However, your messages resulted in 130500 tokens.","code":"context_length_exceeded"}}`, prompt: 130500, window: 128000, ok: true},
		{name: "no numbers", body: `{"error":{"code":"context_length_exceeded"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			prompt, window, ok := ContextOverflowTokens(&APIError{StatusCode: 400, Body: test.body})
			if prompt != test.prompt || window != test.window || ok != test.ok {
				t.Fatalf("ContextOverflowTokens() = %d, %d, %v; want %d, %d, %v", prompt, window, ok, test.prompt, test.window, test.ok)
			}
		})
	}
}
