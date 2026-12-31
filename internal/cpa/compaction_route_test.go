package cpa

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/pluginabi"
	"github.com/Mag1cFall/AIStudio2API/internal/pluginapi"
	"github.com/tidwall/gjson"
)

func TestIsResponsesCompactAlt(t *testing.T) {
	cases := []struct {
		alt  string
		want bool
	}{
		{"responses/compact", true},
		{"/responses/compact", true},
		{"/v1/responses/compact", true},
		{"v1/responses/compact/", true},
		{"  Responses/Compact  ", true},
		{"sse", false},
		{"responses", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := isResponsesCompactAlt(tc.alt); got != tc.want {
			t.Errorf("isResponsesCompactAlt(%q) = %v, want %v", tc.alt, got, tc.want)
		}
	}
}

func TestBuildInternalHTTPRequestResponsesCompactRouting(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)

	p := NewPlugin(func(method string, payload []byte) ([]byte, error) {
		return json.Marshal(pluginabi.Envelope{OK: true, Result: json.RawMessage(`{}`)})
	})
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, []byte(`{}`))
	}()

	cfgYAML := []byte("data_dir: " + filepath.ToSlash(tmpDir) + "\nauto_start: false\nsync_auth_files: false\nmodel_prefix: ais/\n")
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    cfgYAML,
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}

	for _, alt := range []string{"responses/compact", "/responses/compact", "/v1/responses/compact"} {
		req, err := p.buildInternalHTTPRequest(context.Background(), pluginapi.ExecutorRequest{
			Model:   "ais/gemini-4-neon",
			Format:  "openai-response",
			Alt:     alt,
			Payload: []byte(`{"model":"ais/gemini-4-neon","input":[{"type":"message","role":"user","content":"hi"}],"stream":false}`),
		}, false)
		if err != nil {
			t.Fatalf("alt=%q: buildInternalHTTPRequest failed: %v", alt, err)
		}
		if req.URL.Path != "/v1/responses/compact" {
			t.Fatalf("alt=%q: path = %q, want /v1/responses/compact", alt, req.URL.Path)
		}
		if gotAlt := req.URL.Query().Get("alt"); gotAlt != "" {
			t.Fatalf("alt=%q: unexpected query alt=%q", alt, gotAlt)
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatalf("alt=%q: read body: %v", alt, err)
		}
		if gotModel := gjson.GetBytes(body, "model").String(); gotModel != "gemini-4-neon" {
			t.Fatalf("alt=%q: model = %q, want gemini-4-neon", alt, gotModel)
		}
		if gjson.GetBytes(body, "stream").Exists() {
			t.Fatalf("alt=%q: compact request should not contain stream field, got %s", alt, string(body))
		}
	}

	// Empty format with responses/compact alt still resolves to /v1/responses/compact.
	inferredReq, err := p.buildInternalHTTPRequest(context.Background(), pluginapi.ExecutorRequest{
		Model:   "ais/gemini-4-neon",
		Alt:     "responses/compact",
		Payload: []byte(`{"model":"ais/gemini-4-neon","input":[{"type":"message","role":"user","content":"hi"}]}`),
	}, false)
	if err != nil {
		t.Fatalf("inferred buildInternalHTTPRequest failed: %v", err)
	}
	if inferredReq.URL.Path != "/v1/responses/compact" {
		t.Fatalf("inferred path = %q, want /v1/responses/compact", inferredReq.URL.Path)
	}

	// Regular openai-response request without compact alt still routes to /v1/responses with stream set.
	regularReq, err := p.buildInternalHTTPRequest(context.Background(), pluginapi.ExecutorRequest{
		Model:   "ais/gemini-4-neon",
		Format:  "openai-response",
		Payload: []byte(`{"model":"ais/gemini-4-neon","input":"hi"}`),
	}, true)
	if err != nil {
		t.Fatalf("regular buildInternalHTTPRequest failed: %v", err)
	}
	if regularReq.URL.Path != "/v1/responses" {
		t.Fatalf("regular path = %q, want /v1/responses", regularReq.URL.Path)
	}
	regularBody, _ := io.ReadAll(regularReq.Body)
	if !gjson.GetBytes(regularBody, "stream").Bool() {
		t.Fatalf("regular responses request should set stream=true, got %s", string(regularBody))
	}
}
