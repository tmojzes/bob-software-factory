// Package gateway speaks to the Bob gateway: the profiles that describe how
// its gateways differ, and the transport that applies a profile to every
// request.
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
)

// Profile is how one gateway differs from another. The differences are data:
// another gateway is another entry in profiles, not another code path.
type Profile struct {
	// Name is the name ProfileByName was given.
	Name string
	// Base is the gateway's root URL, without a trailing slash. It is empty
	// for a gateway whose URL differs per deployment, and the caller supplies
	// it, from BOB_GATEWAY_URL or the config.
	Base string
	// AuthPrefix is the scheme before the key in the Authorization header,
	// such as "apikey" or "Bearer".
	AuthPrefix string
	// PathPrefix is what every API path starts with, such as "/inference/v1".
	PathPrefix string
	// UserAgent overrides the User-Agent header. Empty uses DefaultUserAgent.
	UserAgent string
	// StripStrict takes tools[*].function.strict out of request bodies.
	StripStrict bool
	// StripReasoning takes reasoning_effort out of request bodies, and
	// reasoning and reasoning_content out of their messages.
	StripReasoning bool
}

// profiles maps a gateway name to its differences. The two known gateways are
// both LiteLLM underneath; they differ in auth, paths and validation, which is
// what a profile names.
var profiles = map[string]Profile{
	// The public Bob gateway, what Bob Shell's own client targets.
	"bob": {
		Name:           "bob",
		Base:           "https://api.us-east.bob.ibm.com",
		AuthPrefix:     "apikey",
		PathPrefix:     "/inference/v1",
		StripStrict:    true,
		StripReasoning: true,
	},
	// The internal gateway, which accepts the OpenAI fields as they are. Its
	// Base is empty because its URL differs per deployment.
	"litellm": {
		Name:       "litellm",
		AuthPrefix: "Bearer",
		PathPrefix: "/v1",
	},
}

// ProfileByName returns the profile of the named gateway.
func ProfileByName(name string) (Profile, bool) {
	p, ok := profiles[name]
	return p, ok
}

// ModelBase is the URL a chat client is rooted at: Base and PathPrefix
// together, as in https://api.us-east.bob.ibm.com/inference/v1.
func (p Profile) ModelBase() string {
	return strings.TrimSuffix(p.Base, "/") + p.PathPrefix
}

// pinnedUserAgent is what the User-Agent says when bob's version cannot be
// read. The gateways expect a bob-shell version.
const pinnedUserAgent = "bob-shell/2.1.0"

// defaultUserAgent remembers the answer of the one bob probe.
var defaultUserAgent = sync.OnceValue(probeUserAgent)

// DefaultUserAgent is the User-Agent the gateways expect: bob-shell/ and the
// version of the installed bob, which is asked once and cached. Without a bob
// that answers it is pinnedUserAgent.
func DefaultUserAgent() string {
	return defaultUserAgent()
}

// The environment variables a child must not inherit: the key, and the marker
// of the Bob session the factory may be running under (bob refuses to start
// with it). internal/proc strips both from the commands it runs; this package
// runs one of its own, and stdlib is all it may use, so it strips them here.
const (
	keyVariable     = "BOB_API_KEY"
	sessionVariable = "BOB_SESSION"
)

// probeTimeout bounds the version probe, so a wedged bob cannot hold up the
// first request.
const probeTimeout = 5 * time.Second

// probeUserAgent reads the version from `bob --version`, whose first line is
// the version and whose later lines are not. The child gets neither the key
// nor the session marker.
func probeUserAgent() string {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bob", "--version")
	cmd.Env = envWithout(os.Environ(), keyVariable, sessionVariable)
	out, err := cmd.Output()
	if err != nil {
		return pinnedUserAgent
	}
	version, _, _ := strings.Cut(string(out), "\n")
	version = strings.TrimSpace(version)
	if version == "" {
		return pinnedUserAgent
	}
	return "bob-shell/" + version
}

// envWithout returns env without the named variables.
func envWithout(env []string, names ...string) []string {
	kept := make([]string, 0, len(env))
	for _, v := range env {
		name, _, _ := strings.Cut(v, "=")
		if !slices.Contains(names, name) {
			kept = append(kept, v)
		}
	}
	return kept
}

// Transport applies a profile to every request. It sets the Authorization and
// User-Agent headers, and rewrites request bodies where the profile's gateway
// rejects fields. The key is held in memory and appears only in the
// Authorization header; it is never logged.
type Transport struct {
	profile Profile
	key     string
	base    http.RoundTripper
}

// NewTransport returns a transport for p that authenticates with key. base is
// the transport that sends the request, normally nil for http.DefaultTransport.
func NewTransport(p Profile, key string, base http.RoundTripper) *Transport {
	if base == nil {
		base = http.DefaultTransport
	}
	return &Transport{profile: p, key: key, base: base}
}

// RoundTrip implements http.RoundTripper.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	// The client keeps its request; this transport changes only its own copy.
	req = req.Clone(req.Context())
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Set("Authorization", t.profile.AuthPrefix+" "+t.key)
	ua := t.profile.UserAgent
	if ua == "" {
		ua = DefaultUserAgent()
	}
	req.Header.Set("User-Agent", ua)
	if (t.profile.StripStrict || t.profile.StripReasoning) && req.Body != nil && req.Body != http.NoBody {
		if err := t.stripBody(req); err != nil {
			return nil, err
		}
	}
	return t.base.RoundTrip(req)
}

// stripBody replaces the request body with one the profile's gateway accepts.
// A body that is not a JSON object is left as it is, for the gateway to judge.
func (t *Transport) stripBody(req *http.Request) error {
	body, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return fmt.Errorf("gateway: reading request body: %w", err)
	}
	if stripped, changed := strip(body, t.profile); changed {
		body = stripped
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	return nil
}

// strip removes the fields p's gateway rejects, and tells whether it removed
// any. Numbers are kept as written rather than as float64.
func strip(body []byte, p Profile) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return body, false
	}
	changed := false
	if p.StripStrict {
		for _, tool := range jsonList(doc["tools"]) {
			fn := jsonObject(jsonObject(tool)["function"])
			if _, ok := fn["strict"]; ok {
				delete(fn, "strict")
				changed = true
			}
		}
	}
	if p.StripReasoning {
		if _, ok := doc["reasoning_effort"]; ok {
			delete(doc, "reasoning_effort")
			changed = true
		}
		for _, msg := range jsonList(doc["messages"]) {
			m := jsonObject(msg)
			for _, key := range []string{"reasoning", "reasoning_content"} {
				if _, ok := m[key]; ok {
					delete(m, key)
					changed = true
				}
			}
		}
	}
	if !changed {
		return body, false
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return body, false
	}
	return out, true
}

// jsonObject is v as a JSON object, or nil if it is not one.
func jsonObject(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// jsonList is v as a JSON array, or nil if it is not one.
func jsonList(v any) []any {
	l, _ := v.([]any)
	return l
}
