package runtime

import (
	"errors"
	"testing"
)

func TestClassifyHTTP(t *testing.T) {
	const html = "<!DOCTYPE html><html><body>Bad gateway</body></html>"
	tests := []struct {
		name   string
		status int
		body   string
		want   error
		not    error
	}{
		{name: "unauthorized", status: 401, body: `{"error":"unauthorized"}`, want: ErrUnavailable, not: ErrFailed},
		{name: "forbidden", status: 403, body: `{"error":"permission_error"}`, want: ErrUnavailable, not: ErrFailed},
		{name: "no credit", status: 402, body: `{"error":"insufficient_quota"}`, want: ErrUnavailable, not: ErrFailed},
		{name: "no credit for team", status: 402, body: `{"error":"team has no credit"}`, want: ErrUnavailable, not: ErrFailed},
		{name: "rate limited", status: 429, body: `{"error":"too many requests"}`, want: ErrRateLimit, not: ErrUnavailable},
		{name: "bad gateway", status: 503, body: html, want: ErrUnavailable, not: ErrFailed},
		{name: "server error", status: 500, body: html, want: ErrUnavailable, not: ErrFailed},
		{name: "not found", status: 404, body: `{"error":"no such model"}`, want: ErrFailed, not: ErrUnavailable},
		{name: "html with another status", status: 400, body: html, want: ErrUnavailable, not: ErrFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := classifyHTTP(tt.status, tt.body)
			if err == nil {
				t.Fatalf("classifyHTTP(%d, %q) = nil, want %v", tt.status, tt.body, tt.want)
			}
			if !errors.Is(err, tt.want) {
				t.Errorf("classifyHTTP(%d, %q) = %v, want %v", tt.status, tt.body, err, tt.want)
			}
			if errors.Is(err, tt.not) {
				t.Errorf("classifyHTTP(%d, %q) = %v, must not be %v", tt.status, tt.body, err, tt.not)
			}
		})
	}
}

func TestUsageTotal(t *testing.T) {
	// Cached tokens are part of the prompt, so they do not count twice.
	u := Usage{PromptTokens: 10, CompletionTokens: 5, CachedTokens: 3, Turns: 2, Calls: 3}
	if got, want := u.Total(), int64(15); got != want {
		t.Errorf("Total() = %d, want %d", got, want)
	}
}

func TestAgentNames(t *testing.T) {
	tests := []struct {
		got  Agent
		want string
	}{
		{SpecWriter, "spec-writer"},
		{Builder, "builder"},
		{Tester, "tester"},
		{Reviewer("spec"), "reviewer-spec"},
	}
	for _, tt := range tests {
		if string(tt.got) != tt.want {
			t.Errorf("agent = %q, want %q", tt.got, tt.want)
		}
	}
}
