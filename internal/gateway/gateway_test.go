package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// captured is what the test server saw of one request.
type captured struct {
	method string
	path   string
	ua     string
	auth   string
	body   string
	length int64
}

// capture is a test server that records the request it is sent.
type capture struct {
	t   *testing.T
	srv *httptest.Server
	ch  chan captured
}

func newCapture(t *testing.T) *capture {
	t.Helper()
	c := &capture{t: t, ch: make(chan captured, 1)}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.ch <- captured{
			method: r.Method,
			path:   r.URL.Path,
			ua:     r.Header.Get("User-Agent"),
			auth:   r.Header.Get("Authorization"),
			body:   string(body),
			length: r.ContentLength,
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

// post sends body through tr to path and returns what the server saw.
func (c *capture) post(tr *Transport, path, body string) captured {
	c.t.Helper()
	req, err := http.NewRequest(http.MethodPost, c.srv.URL+path, strings.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		c.t.Fatalf("status %d", resp.StatusCode)
	}
	return <-c.ch
}

// object decodes a JSON object whose members are kept raw.
func object(t *testing.T, body string) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("not a JSON object: %v\n%s", err, body)
	}
	return m
}

// stringField is a string member of a JSON object.
func stringField(t *testing.T, m map[string]json.RawMessage, name string) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(m[name], &s); err != nil {
		t.Fatalf("%q is not a string: %v", name, err)
	}
	return s
}

func TestTransportSetsHeadersAndStrips(t *testing.T) {
	p, ok := ProfileByName("bob")
	if !ok {
		t.Fatal("no bob profile")
	}
	if p.Base != "https://api.us-east.bob.ibm.com" || p.AuthPrefix != "apikey" || p.PathPrefix != "/inference/v1" {
		t.Fatalf("bob profile is %+v", p)
	}
	if want := p.Base + "/inference/v1"; p.ModelBase() != want {
		t.Errorf("ModelBase %q, want %q", p.ModelBase(), want)
	}

	const body = `{
		"model": "premium",
		"stream": false,
		"reasoning_effort": "high",
		"tools": [{"type": "function", "function": {
			"name": "bash", "description": "run a command", "strict": true,
			"parameters": {"type": "object", "properties": {"command": {"type": "string"}}}
		}}],
		"messages": [
			{"role": "assistant", "content": "thinking", "reasoning": "why", "reasoning_content": "why too"},
			{"role": "user", "content": "build it"}
		]
	}`
	c := newCapture(t)
	got := c.post(NewTransport(p, "bob-key", nil), p.PathPrefix+"/chat/completions", body)

	if got.method != http.MethodPost || got.path != "/inference/v1/chat/completions" {
		t.Errorf("%s %s", got.method, got.path)
	}
	if !strings.HasPrefix(got.ua, "bob-shell/") {
		t.Errorf("User-Agent %q", got.ua)
	}
	if got.auth != "apikey bob-key" {
		t.Errorf("Authorization %q", got.auth)
	}
	if got.length != int64(len(got.body)) {
		t.Errorf("Content-Length %d, body is %d bytes", got.length, len(got.body))
	}

	m := object(t, got.body)
	if _, ok := m["reasoning_effort"]; ok {
		t.Error("reasoning_effort survived")
	}
	if s := stringField(t, m, "model"); s != "premium" {
		t.Errorf("model %q", s)
	}
	if _, ok := m["stream"]; !ok {
		t.Error("stream did not survive")
	}

	var tools []map[string]json.RawMessage
	if err := json.Unmarshal(m["tools"], &tools); err != nil || len(tools) != 1 {
		t.Fatalf("tools: %v, %d of them", err, len(tools))
	}
	var fn map[string]json.RawMessage
	if err := json.Unmarshal(tools[0]["function"], &fn); err != nil {
		t.Fatalf("tools[0].function: %v", err)
	}
	if _, ok := fn["strict"]; ok {
		t.Error("tools[0].function.strict survived")
	}
	if s := stringField(t, fn, "name"); s != "bash" {
		t.Errorf("tools[0].function.name %q", s)
	}
	if _, ok := fn["parameters"]; !ok {
		t.Error("tools[0].function.parameters did not survive")
	}

	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(m["messages"], &msgs); err != nil || len(msgs) != 2 {
		t.Fatalf("messages: %v, %d of them", err, len(msgs))
	}
	for _, key := range []string{"reasoning", "reasoning_content"} {
		if _, ok := msgs[0][key]; ok {
			t.Errorf("messages[0].%s survived", key)
		}
	}
	if s := stringField(t, msgs[0], "content"); s != "thinking" {
		t.Errorf("messages[0].content %q", s)
	}
	if s := stringField(t, msgs[1], "content"); s != "build it" {
		t.Errorf("messages[1].content %q", s)
	}
}

func TestTransportLiteLLMProfile(t *testing.T) {
	p, ok := ProfileByName("litellm")
	if !ok {
		t.Fatal("no litellm profile")
	}
	if p.AuthPrefix != "Bearer" || p.PathPrefix != "/v1" || p.StripStrict || p.StripReasoning {
		t.Fatalf("litellm profile is %+v", p)
	}
	if p.Base != "" {
		t.Errorf("Base %q: the caller supplies it from BOB_GATEWAY_URL or config", p.Base)
	}

	const body = `{"model":"rits/x","reasoning_effort":"high","tools":[{"function":{"strict":true}}],"messages":[{"reasoning_content":"kept"}]}`
	c := newCapture(t)
	got := c.post(NewTransport(p, "litellm-key", nil), p.PathPrefix+"/chat/completions", body)

	if got.auth != "Bearer litellm-key" {
		t.Errorf("Authorization %q", got.auth)
	}
	if !strings.HasPrefix(got.ua, "bob-shell/") {
		t.Errorf("User-Agent %q", got.ua)
	}
	if got.body != body {
		t.Errorf("body was rewritten:\n got %s\nwant %s", got.body, body)
	}
	if got.length != int64(len(body)) {
		t.Errorf("Content-Length %d, body is %d bytes", got.length, len(body))
	}
}

// resetUserAgent clears the cached answer so the test probes bob again.
func resetUserAgent(t *testing.T) {
	t.Helper()
	defaultUserAgent = sync.OnceValue(probeUserAgent)
	t.Cleanup(func() { defaultUserAgent = sync.OnceValue(probeUserAgent) })
}

// writeBob puts a fake bob on a directory of its own and returns the
// directory, for PATH.
func writeBob(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bob"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestDefaultUserAgent(t *testing.T) {
	t.Run("from bob", func(t *testing.T) {
		dir := writeBob(t, "echo 2.1.0\n")
		t.Setenv("PATH", dir)
		resetUserAgent(t)
		if got := DefaultUserAgent(); got != "bob-shell/2.1.0" {
			t.Errorf("User-Agent %q", got)
		}
		// It is asked once: a different answer afterwards changes nothing.
		if err := os.WriteFile(filepath.Join(dir, "bob"), []byte("#!/bin/sh\necho 9.9.9\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := DefaultUserAgent(); got != "bob-shell/2.1.0" {
			t.Errorf("User-Agent %q after a second call", got)
		}
	})
	t.Run("probes the version", func(t *testing.T) {
		// 2.1.0 is also the fallback, so a version of its own proves the probe.
		t.Setenv("PATH", writeBob(t, "echo 9.9.9\n"))
		resetUserAgent(t)
		if got := DefaultUserAgent(); got != "bob-shell/9.9.9" {
			t.Errorf("User-Agent %q", got)
		}
	})
	t.Run("without bob", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		resetUserAgent(t)
		if got := DefaultUserAgent(); got != "bob-shell/2.1.0" {
			t.Errorf("User-Agent %q, want the pinned fallback", got)
		}
	})
	t.Run("when bob fails", func(t *testing.T) {
		t.Setenv("PATH", writeBob(t, "exit 1\n"))
		resetUserAgent(t)
		if got := DefaultUserAgent(); got != "bob-shell/2.1.0" {
			t.Errorf("User-Agent %q, want the pinned fallback", got)
		}
	})
	t.Run("without the key or session marker", func(t *testing.T) {
		// A bob that says "leaked" instead of its version if either variable
		// reached it.
		const script = `if [ -n "${BOB_API_KEY+x}" ] || [ -n "${BOB_SESSION+x}" ]; then echo leaked; else echo 4.5.6; fi` + "\n"
		t.Setenv("PATH", writeBob(t, script))
		t.Setenv("BOB_API_KEY", "not-for-the-probe")
		t.Setenv("BOB_SESSION", "not-for-the-probe")
		resetUserAgent(t)
		if got := DefaultUserAgent(); got != "bob-shell/4.5.6" {
			t.Errorf("User-Agent %q: the probe inherited the key or the session marker", got)
		}
	})
}
