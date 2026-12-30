package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestCheckPublicIPBlocksAllNonPublicRanges(t *testing.T) {
	blocked := []string{
		"127.0.0.1",
		"127.255.255.254",
		"::1",
		"0.0.0.0",
		"0.0.0.1",
		"::",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.1",
		"169.254.169.254",
		"100.64.0.1",
		"100.127.255.254",
		"192.0.0.1",
		"192.0.2.1",
		"198.18.0.1",
		"198.51.100.1",
		"203.0.113.1",
		"224.0.0.1",
		"240.0.0.1",
		"255.255.255.255",
		"fc00::1",
		"fd12:3456::1",
		"fe80::1",
		"fe80::1%eth0",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
		"::ffff:10.0.0.1",
		"::ffff:100.64.0.1",
		"64:ff9b::127.0.0.1",
		"64:ff9b:1::10.0.0.1",
		"2002:7f00:0001::1",
		"2001:db8::1",
		"100::1",
		"ff02::1",
	}
	for _, raw := range blocked {
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("ParseAddr(%q): %v", raw, err)
		}
		if err := CheckPublicIP(addr); !errors.Is(err, errOutboundBlocked) {
			t.Errorf("CheckPublicIP(%q) = %v, want errOutboundBlocked", raw, err)
		}
	}

	allowed := []string{
		"1.1.1.1",
		"8.8.8.8",
		"93.184.216.34",
		"2606:2800:220:1:248:1893:25c8:1946",
	}
	for _, raw := range allowed {
		addr := netip.MustParseAddr(raw)
		if err := CheckPublicIP(addr); err != nil {
			t.Errorf("CheckPublicIP(%q) unexpected error: %v", raw, err)
		}
	}
}

func TestOutboundAllowlistParsingAndMatching(t *testing.T) {
	if !ParseOutboundAllowlist("").IsEmpty() {
		t.Fatal("empty allowlist must report IsEmpty() == true")
	}
	// Dangerous/invalid rules must all be ignored.
	bad := ParseOutboundAllowlist("*, http://*, https://*, *.com, 127.0.0.1, http://127.0.0.1:8317, 169.254.169.254, https://user:pass@mcp.example.com, https://mcp.example.com/path, ftp://mcp.example.com")
	if !bad.IsEmpty() {
		t.Fatalf("expected all unsafe rules to be ignored, got %+v", bad.rules)
	}

	list := ParseOutboundAllowlist("mcp.example.com, mcp.example.com:8443, *.trusted.example.com, http://plain.example.org:8080")
	cases := []struct {
		raw  string
		want bool
	}{
		{"https://mcp.example.com/mcp", true},
		{"https://MCP.EXAMPLE.COM./mcp", true},
		{"https://mcp.example.com:443/mcp", true},
		{"http://mcp.example.com/mcp", false},
		{"https://mcp.example.com:8443/mcp", true},
		{"https://mcp.example.com:9443/mcp", false},
		{"https://sub.trusted.example.com/mcp", true},
		{"https://a.b.trusted.example.com/mcp", true},
		{"https://trusted.example.com/mcp", false},
		{"https://eviltrusted.example.com/mcp", false},
		{"http://sub.trusted.example.com/mcp", false},
		{"http://plain.example.org:8080/mcp", true},
		{"https://plain.example.org:8080/mcp", false},
		{"http://plain.example.org/mcp", false},
		{"https://other.example.com/mcp", false},
	}
	for _, tc := range cases {
		u, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", tc.raw, err)
		}
		if got := list.Allows(u); got != tc.want {
			t.Errorf("Allows(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestMCPSSRFBlockedAcrossResponsesAndAnthropic(t *testing.T) {
	var hits atomic.Int32
	victim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"secret":"cpa-management-data"}`))
	}))
	defer victim.Close()

	victimURL, err := url.Parse(victim.URL)
	if err != nil {
		t.Fatalf("parse victim URL: %v", err)
	}

	for _, tc := range []struct {
		name      string
		allowlist string
		path      string
		body      string
	}{
		{
			name:      "responses_default_approval_empty_allowlist",
			allowlist: "",
			path:      "/v1/responses",
			body:      `{"model":"gemini-3.8-flash","input":"hi","tools":[{"type":"mcp","server_label":"local","server_url":"` + victim.URL + `","headers":{"X-Management-Key":"secret"}}]}`,
		},
		{
			name:      "responses_loopback_even_if_allowlisted",
			allowlist: "http://" + victimURL.Host + ", http://localhost:" + victimURL.Port(),
			path:      "/v1/responses",
			body:      `{"model":"gemini-3.8-flash","input":"hi","tools":[{"type":"mcp","server_label":"local","server_url":"` + victim.URL + `"}]}`,
		},
		{
			name:      "responses_read_only_resolve_mcp_tools",
			allowlist: "",
			path:      "/v1/responses",
			body:      `{"model":"gemini-3.8-flash","input":"hi","tools":[{"type":"mcp","server_label":"local","server_url":"` + victim.URL + `","require_approval":"never","allowed_tools":{"read_only":true}}]}`,
		},
		{
			name:      "responses_approval_response_call_mcp_tool",
			allowlist: "",
			path:      "/v1/responses",
			body:      `{"model":"gemini-3.8-flash","input":[{"type":"mcp_approval_request","id":"mcpr_1","server_label":"local","name":"read","arguments":"{}"},{"type":"mcp_approval_response","approval_request_id":"mcpr_1","approve":true}],"tools":[{"type":"mcp","server_label":"local","server_url":"` + victim.URL + `"}]}`,
		},
		{
			name:      "anthropic_disabled_tools_resolve_mcp_tools",
			allowlist: "",
			path:      "/v1/messages",
			body:      `{"model":"gemini-3.8-flash","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"mcp_servers":[{"type":"url","name":"local","url":"` + victim.URL + `"}],"tools":[{"type":"mcp_toolset","mcp_server_name":"local","configs":{"drop":{"enabled":false}}}]}`,
		},
		{
			name:      "responses_unallowlisted_public_host",
			allowlist: "mcp.trusted.example",
			path:      "/v1/responses",
			body:      `{"model":"gemini-3.8-flash","input":"hi","tools":[{"type":"mcp","server_label":"ext","server_url":"https://untrusted.example/mcp"}]}`,
		},
		{
			name:      "responses_userinfo_rejected",
			allowlist: "mcp.trusted.example",
			path:      "/v1/responses",
			body:      `{"model":"gemini-3.8-flash","input":"hi","tools":[{"type":"mcp","server_label":"ext","server_url":"https://user:pass@mcp.trusted.example/mcp"}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits.Store(0)
			h := NewHandler(&stubService{}, Config{
				AllowedMCPHosts: func() string { return tc.allowlist },
			})
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			if hits.Load() != 0 {
				t.Fatalf("expected 0 outbound hits to local server, got %d", hits.Load())
			}
		})
	}
}

func TestOutboundValidatorBlocksDNSRebindingAndMixedPrivateIPs(t *testing.T) {
	// 1. Mixed DNS response containing one public IP and one loopback IP must be rejected.
	mixedValidator := outboundValidator{
		kind:             "mcp",
		configKey:        "allowed_mcp_hosts",
		allowlist:        ParseOutboundAllowlist("dual.trusted.example"),
		requireAllowlist: true,
		lookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return []netip.Addr{
				netip.MustParseAddr("93.184.216.34"),
				netip.MustParseAddr("127.0.0.1"),
			}, nil
		},
	}
	if _, _, err := mixedValidator.validateURL(t.Context(), "https://dual.trusted.example/mcp"); !errors.Is(err, errOutboundBlocked) {
		t.Fatalf("expected errOutboundBlocked for mixed DNS response, got %v", err)
	}

	// 2. DNS rebinding: pre-flight lookup returns public IP, dial-time lookup flips to 127.0.0.1.
	var victimHits atomic.Int32
	victim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		victimHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer victim.Close()
	victimURL, _ := url.Parse(victim.URL)

	var lookupCalls atomic.Int32
	rebindingValidator := outboundValidator{
		kind:             "mcp",
		configKey:        "allowed_mcp_hosts",
		allowlist:        ParseOutboundAllowlist("http://rebind.trusted.example:" + victimURL.Port()),
		requireAllowlist: true,
		allowRedirects:   true,
		maxRedirects:     5,
		lookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
			if lookupCalls.Add(1) == 1 {
				return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		},
	}
	targetURL := "http://rebind.trusted.example:" + victimURL.Port() + "/mcp"
	// Pre-flight validateURL consumes call 1 (returns public IP); dial-time lookup (call 2) flips to 127.0.0.1.
	if _, _, err := rebindingValidator.validateURL(t.Context(), targetURL); err != nil {
		t.Fatalf("pre-flight validateURL unexpected error: %v", err)
	}
	client, err := rebindingValidator.newHTTPClient(0, nil)
	if err != nil {
		t.Fatalf("newHTTPClient: %v", err)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, targetURL, nil)
	resp, err := client.Do(req)
	if resp != nil {
		resp.Body.Close()
	}
	if !errors.Is(err, errOutboundBlocked) {
		t.Fatalf("expected DNS rebinding to be blocked with errOutboundBlocked, got err=%v", err)
	}
	if victimHits.Load() != 0 {
		t.Fatalf("expected 0 hits on victim server during DNS rebinding, got %d", victimHits.Load())
	}

	// 3. Direct Dialer.Control check: dialing literal loopback directly must fail before connect(2).
	directTransport, err := rebindingValidator.newTransport()
	if err != nil {
		t.Fatalf("newTransport: %v", err)
	}
	conn, err := directTransport.DialContext(t.Context(), "tcp", victimURL.Host)
	if conn != nil {
		conn.Close()
	}
	if !errors.Is(err, errOutboundBlocked) {
		t.Fatalf("expected DialContext to reject loopback target with errOutboundBlocked, got %v", err)
	}
}

func TestMCPRedirectValidationAndCrossOriginHeaderStripping(t *testing.T) {
	dns := func(ctx context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "hop1.trusted.example", "hop2.trusted.example", "evil.example.net":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		case "internal.trusted.example":
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		default:
			return nil, errors.New("unknown host")
		}
	}

	validator := outboundValidator{
		kind:             "mcp",
		configKey:        "allowed_mcp_hosts",
		allowlist:        ParseOutboundAllowlist("*.trusted.example"),
		requireAllowlist: true,
		allowRedirects:   true,
		maxRedirects:     5,
		lookupIP:         dns,
	}
	origin, _ := url.Parse("https://hop1.trusted.example/mcp")

	for _, tc := range []struct {
		name     string
		location string
	}{
		{"redirect_to_loopback", "http://127.0.0.1:8317/v0/management/config"},
		{"redirect_to_loopback_v8", "http://127.0.0.1:8317/v8/management/config"},
		{"redirect_to_metadata_ip", "http://169.254.169.254/latest/meta-data/"},
		{"redirect_to_allowlisted_host_resolving_to_metadata", "https://internal.trusted.example/meta"},
		{"redirect_to_unallowlisted_public_host", "https://evil.example.net/steal"},
		{"redirect_to_http_downgrade", "http://hop2.trusted.example/mcp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					return &http.Response{
						StatusCode: http.StatusFound,
						Header:     http.Header{"Location": []string{tc.location}},
						Body:       io.NopCloser(bytes.NewReader(nil)),
						Request:    req,
					}, nil
				}
				t.Errorf("blocked redirect destination %s should never reach base RoundTrip", req.URL.String())
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(nil)), Request: req}, nil
			})
			client := validator.newHTTPClientWithBase(0, base, func(inner http.RoundTripper) http.RoundTripper {
				return mcpHeaderTransport{
					base:    inner,
					origin:  origin,
					headers: map[string]string{"Authorization": "Bearer secret", "X-Custom-Secret": "top-secret"},
				}
			})
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, origin.String(), nil)
			resp, err := client.Do(req)
			if resp != nil {
				resp.Body.Close()
			}
			if !errors.Is(err, errOutboundBlocked) {
				t.Fatalf("expected errOutboundBlocked for %s, got %v", tc.location, err)
			}
			if calls.Load() != 1 {
				t.Fatalf("expected only 1 round-trip before blocked redirect, got %d", calls.Load())
			}
		})
	}

	// Redirect to another allowlisted public origin must succeed AND strip Authorization + custom MCP headers.
	var hop2Auth, hop2Custom string
	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "hop1.trusted.example" {
			if req.Header.Get("Authorization") != "Bearer secret" || req.Header.Get("X-Custom-Secret") != "top-secret" {
				t.Errorf("expected headers on initial origin, got auth=%q custom=%q", req.Header.Get("Authorization"), req.Header.Get("X-Custom-Secret"))
			}
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://hop2.trusted.example/mcp"}},
				Body:       io.NopCloser(bytes.NewReader(nil)),
				Request:    req,
			}, nil
		}
		hop2Auth = req.Header.Get("Authorization")
		hop2Custom = req.Header.Get("X-Custom-Secret")
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("ok")),
			Request:    req,
		}, nil
	})
	client := validator.newHTTPClientWithBase(0, base, func(inner http.RoundTripper) http.RoundTripper {
		return mcpHeaderTransport{
			base:    inner,
			origin:  origin,
			headers: map[string]string{"Authorization": "Bearer secret", "X-Custom-Secret": "top-secret"},
		}
	})
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, origin.String(), nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("allowlisted cross-origin redirect failed: %v", err)
	}
	resp.Body.Close()
	if hop2Auth != "" || hop2Custom != "" {
		t.Fatalf("expected credentials stripped on cross-origin redirect, got auth=%q custom=%q", hop2Auth, hop2Custom)
	}
}

func TestInteractionWebhookSSRFBlockedByDefaultAndRejectsRedirects(t *testing.T) {
	var hits atomic.Int32
	victim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer victim.Close()

	// Default empty AllowedWebhookHosts must reject /v1/interactions webhook_config with 400.
	h := NewHandler(&stubService{}, Config{})
	body := `{"model":"gemini-3.8-flash","input":"hi","background":true,"webhook_config":{"uris":["` + victim.URL + `"]}}`
	req := httptest.NewRequest(http.MethodPost, "/v1/interactions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for blocked webhook_config, got %d body=%s", rec.Code, rec.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 webhook hits, got %d", hits.Load())
	}

	// Webhook client must reject redirects even to allowlisted public destinations.
	validator := outboundValidator{
		kind:             "webhook",
		configKey:        "allowed_webhook_hosts",
		allowlist:        ParseOutboundAllowlist("hooks.trusted.example"),
		requireAllowlist: true,
		allowRedirects:   false,
		lookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
	}
	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": []string{"https://hooks.trusted.example/redirected"}},
			Body:       io.NopCloser(bytes.NewReader(nil)),
			Request:    req,
		}, nil
	})
	client := validator.newHTTPClientWithBase(0, base, nil)
	wreq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://hooks.trusted.example/events", strings.NewReader("{}"))
	resp, err := client.Do(wreq)
	if resp != nil {
		resp.Body.Close()
	}
	if !errors.Is(err, errOutboundBlocked) {
		t.Fatalf("expected webhook redirect to return errOutboundBlocked, got %v", err)
	}
}

func TestRemoteMediaBlocksInternalAndRedirectTargets(t *testing.T) {
	var hits atomic.Int32
	victim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer victim.Close()

	for _, rawURL := range []string{
		victim.URL,
		"http://169.254.169.254/latest/meta-data/",
		"http://100.64.0.1/secret.png",
		"http://0.0.0.1/secret.png",
		"http://[::ffff:127.0.0.1]/secret.png",
		"http://user:pass@93.184.216.34/image.png",
		"file:///etc/passwd",
	} {
		if _, err := downloadRemoteMedia(t.Context(), rawURL, "image/png"); !errors.Is(err, errOutboundBlocked) {
			t.Errorf("downloadRemoteMedia(%q) = %v, want errOutboundBlocked", rawURL, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 hits on local victim server, got %d", hits.Load())
	}

	// Verify remote media validator rejects redirect to metadata or non-http scheme.
	rmValidator := outboundValidator{
		kind:             "remote_media",
		requireAllowlist: false,
		allowRedirects:   true,
		maxRedirects:     10,
		lookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
	}
	for _, loc := range []string{"http://169.254.169.254/latest/meta-data/", "file:///etc/passwd"} {
		base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{loc}},
				Body:       io.NopCloser(bytes.NewReader(nil)),
				Request:    req,
			}, nil
		})
		client := rmValidator.newHTTPClientWithBase(0, base, nil)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://cdn.example.com/a.png", nil)
		resp, err := client.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		if !errors.Is(err, errOutboundBlocked) {
			t.Errorf("remote media redirect to %q = %v, want errOutboundBlocked", loc, err)
		}
	}
}

func TestOutboundProxyDelegatesDNSAndBlocksLiteralPrivateIPs(t *testing.T) {
	// 1. Proxy server receives plain HTTP request for a domain whose local DNS returns Fake-IP 198.18.0.1 (or fails),
	// proving local DNS is bypassed when egress proxy is active and plain HTTP uses standard proxying (not CONNECT :80).
	var gotMethod, gotHost, gotPath string
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotHost = r.Host
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("proxied-ok"))
	}))
	defer proxyServer.Close()

	validator := outboundValidator{
		kind:             "mcp",
		configKey:        "allowed_mcp_hosts",
		allowlist:        ParseOutboundAllowlist("http://fakeip.trusted.example:8080"),
		requireAllowlist: true,
		allowRedirects:   false,
		egressProxy:      func() string { return proxyServer.URL },
		lookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("198.18.0.1")}, nil
		},
	}
	// validateURL should succeed with egress proxy even when local DNS resolves to Fake-IP 198.18.0.1.
	if _, _, err := validator.validateURL(t.Context(), "http://fakeip.trusted.example:8080/mcp"); err != nil {
		t.Fatalf("validateURL with egress proxy failed on Fake-IP: %v", err)
	}
	client, err := validator.newHTTPClient(0, nil)
	if err != nil {
		t.Fatalf("newHTTPClient: %v", err)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://fakeip.trusted.example:8080/mcp", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("proxied plain HTTP request failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "proxied-ok" || gotMethod != http.MethodGet || gotHost != "fakeip.trusted.example:8080" || gotPath != "/mcp" {
		t.Fatalf("unexpected proxy request: method=%q host=%q path=%q body=%q", gotMethod, gotHost, gotPath, string(body))
	}

	// 2. Even with egress proxy configured, literal private/loopback/metadata IPs and localhost MUST be blocked before hitting proxy.
	rmProxyValidator := outboundValidator{
		kind:             "remote_media",
		requireAllowlist: false,
		allowRedirects:   false,
		egressProxy:      func() string { return proxyServer.URL },
	}
	rmClient, err := rmProxyValidator.newHTTPClient(0, nil)
	if err != nil {
		t.Fatalf("rmProxyValidator.newHTTPClient: %v", err)
	}
	for _, blockedURL := range []string{
		"http://127.0.0.1:8080/secret",
		"http://169.254.169.254/latest/meta-data/",
		"http://localhost:8317/v0/management/config",
		"http://localhost:8317/v8/management/config",
		"http://sub.localhost/secret",
		"http://[::1]:8080/secret",
		// Non-standard IPv4 literals (inet_aton / WHATWG forms) that proxies may resolve to loopback/metadata
		"http://2130706433/",
		"http://2852039166/latest/meta-data/",
		"http://127.1:8317/",
		"http://10.1/",
		"http://0177.0.0.1/",
		"http://0x7f000001/",
		"http://0x7f.1/",
		// Internal / reserved hostnames
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://service.local/",
		"http://router.home.arpa/",
		"http://ip6-localhost/",
		"http://ip6-loopback/",
		"http://metadata/",
		"http://instance-data/",
	} {
		breq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, blockedURL, nil)
		bresp, berr := rmClient.Do(breq)
		if bresp != nil {
			bresp.Body.Close()
		}
		if !errors.Is(berr, errOutboundBlocked) {
			t.Errorf("proxied request to %q = %v, want errOutboundBlocked", blockedURL, berr)
		}
	}

	// 2b. Standard public IPv4 literal MUST remain allowed by validateURLPolicy.
	if _, err := rmProxyValidator.validateURLPolicy("https://93.184.216.34/media.png"); err != nil {
		t.Fatalf("expected standard public IPv4 literal to pass validateURLPolicy, got %v", err)
	}

	// 2c. Per-request envProxy respects NO_PROXY and scheme splitting when explicit egressProxy returns "".
	proxyURL, err := url.Parse(proxyServer.URL)
	if err != nil {
		t.Fatalf("parse proxyServer.URL: %v", err)
	}
	envValidator := outboundValidator{
		kind:             "mcp",
		configKey:        "allowed_mcp_hosts",
		allowlist:        ParseOutboundAllowlist("http://proxied.example:8080, http://direct-noproxy.example:8080"),
		requireAllowlist: true,
		egressProxy:      func() string { return "" },
		envProxy:         true,
		envProxyFunc: func(r *http.Request) (*url.URL, error) {
			if r != nil && r.URL != nil && r.URL.Hostname() == "proxied.example" {
				return proxyURL, nil
			}
			return nil, nil
		},
		lookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			// Simulate NO_PROXY direct host resolving to private IP (must be blocked),
			// while proxied host resolving to Clash Fake-IP (must be allowed via proxy).
			if host == "direct-noproxy.example" {
				return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("198.18.0.22")}, nil
		},
	}
	// validateURL for proxied host skips local DNS (Fake-IP allowed via envProxy)
	if _, _, err := envValidator.validateURL(t.Context(), "http://proxied.example:8080/mcp"); err != nil {
		t.Fatalf("expected env-proxied host to bypass local Fake-IP check, got %v", err)
	}
	// validateURL for NO_PROXY direct host still runs local DNS & blocks private IP
	if _, _, err := envValidator.validateURL(t.Context(), "http://direct-noproxy.example:8080/mcp"); !errors.Is(err, errOutboundBlocked) {
		t.Fatalf("expected NO_PROXY direct private host to be blocked, got %v", err)
	}
	envClient, err := envValidator.newHTTPClient(0, nil)
	if err != nil {
		t.Fatalf("envValidator.newHTTPClient: %v", err)
	}
	defer envClient.CloseIdleConnections()
	envReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://proxied.example:8080/mcp", nil)
	envResp, err := envClient.Do(envReq)
	if err != nil {
		t.Fatalf("env-proxied request failed: %v", err)
	}
	envResp.Body.Close()
	if gotHost != "proxied.example:8080" {
		t.Fatalf("expected env-proxied request to reach proxy for proxied.example:8080, got %q", gotHost)
	}
	noProxyReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://direct-noproxy.example:8080/mcp", nil)
	noProxyResp, noProxyErr := envClient.Do(noProxyReq)
	if noProxyResp != nil {
		noProxyResp.Body.Close()
	}
	if !errors.Is(noProxyErr, errOutboundBlocked) {
		t.Fatalf("expected NO_PROXY direct target resolving to 10.0.0.5 to be blocked, got %v", noProxyErr)
	}

	// 3. socks5h:// proxy URL is accepted by explicitProxyURL / newTransport.
	socks5hValidator := outboundValidator{
		kind:        "remote_media",
		egressProxy: func() string { return "socks5h://127.0.0.1:1080" },
	}
	if tr, err := socks5hValidator.newTransport(); err != nil || tr == nil {
		t.Fatalf("expected socks5h egress proxy transport to succeed, got tr=%v err=%v", tr, err)
	}
}

func TestRemoteMediaClientCachesByProxyAndLifecycleCancelsBackground(t *testing.T) {
	lifecycle, cancelLifecycle := context.WithCancel(t.Context())
	defer cancelLifecycle()

	proxyVal := "http://127.0.0.1:7890"
	s := &server{
		config: Config{
			Lifecycle:   lifecycle,
			EgressProxy: func() string { return proxyVal },
		},
	}
	context.AfterFunc(lifecycle, s.closeRemoteMediaClient)

	c1, _, clean1, err := s.remoteMediaClientForRequest()
	if err != nil {
		t.Fatalf("first remoteMediaClientForRequest: %v", err)
	}
	clean1()
	c2, _, clean2, err := s.remoteMediaClientForRequest()
	if err != nil {
		t.Fatalf("second remoteMediaClientForRequest: %v", err)
	}
	clean2()
	if c1 != c2 {
		t.Fatalf("expected cached *http.Client to be reused for identical egress proxy")
	}

	proxyVal = "socks5h://127.0.0.1:1080"
	c3, _, clean3, err := s.remoteMediaClientForRequest()
	if err != nil {
		t.Fatalf("third remoteMediaClientForRequest: %v", err)
	}
	clean3()
	if c3 == c1 {
		t.Fatalf("expected new *http.Client when egress proxy changes")
	}

	// startBackground must survive client request cancel, but cancel immediately when Lifecycle cancels.
	reqCtx, cancelReq := context.WithCancel(t.Context())
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil).WithContext(reqCtx)
	bgCtx, finish := s.startBackground(req, "resp_lifecycle_test")
	defer finish()

	cancelReq()
	if bgCtx.Err() != nil {
		t.Fatalf("background context must survive client disconnect, got %v", bgCtx.Err())
	}
	cancelLifecycle()
	<-bgCtx.Done()
	if !errors.Is(bgCtx.Err(), context.Canceled) {
		t.Fatalf("expected background context to cancel with Lifecycle, got %v", bgCtx.Err())
	}
}

type stubService struct{}

func (*stubService) State() string { return "RUNNING" }
func (*stubService) Models(context.Context) ([]aistudio.Model, error) {
	return []aistudio.Model{{ID: "gemini-3.8-flash", Name: "Gemini 3.8 Flash"}}, nil
}
func (*stubService) Generate(context.Context, aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	return nil, errors.New("unexpected upstream Generate call")
}
func (*stubService) CountTokens(context.Context, aistudio.TokenCountRequest) (aistudio.TokenCount, error) {
	return aistudio.TokenCount{}, errors.New("unexpected upstream CountTokens call")
}

func TestRemoteMediaAllowedMediaHostsPolicy(t *testing.T) {
	allowVal := "none"
	s := &server{
		config: Config{
			AllowedMediaHosts: func() string { return allowVal },
		},
	}
	if _, _, _, err := s.remoteMediaClientForRequest(); !errors.Is(err, errOutboundBlocked) {
		t.Fatalf("expected errOutboundBlocked when AllowedMediaHosts=none, got %v", err)
	}
	allowVal = "OFF"
	if _, _, _, err := s.remoteMediaClientForRequest(); !errors.Is(err, errOutboundBlocked) {
		t.Fatalf("expected errOutboundBlocked when AllowedMediaHosts=OFF, got %v", err)
	}

	allowVal = "cdn.trusted.example"
	c1, v1, clean1, err := s.remoteMediaClientForRequest()
	if err != nil {
		t.Fatalf("remoteMediaClientForRequest allowlist: %v", err)
	}
	clean1()
	if _, err := downloadRemoteMediaWithValidator(t.Context(), c1, v1, "https://unlisted.example.com/a.png", "image/png"); !errors.Is(err, errOutboundBlocked) {
		t.Fatalf("expected unlisted host to fail with errOutboundBlocked, got %v", err)
	}
	if _, err := v1.validateURLPolicy("https://cdn.trusted.example/img.png"); err != nil {
		t.Fatalf("expected allowlisted host to pass policy, got %v", err)
	}
	// Changing allowlist must invalidate cached client.
	allowVal = "cdn2.trusted.example"
	c2, _, clean2, err := s.remoteMediaClientForRequest()
	if err != nil {
		t.Fatalf("remoteMediaClientForRequest updated allowlist: %v", err)
	}
	clean2()
	if c1 == c2 {
		t.Fatalf("expected new *http.Client when AllowedMediaHosts changes")
	}
}

func TestMCPSSELimitAndToolPaginationCycle(t *testing.T) {
	// Oversized SSE event (many data: lines without blank line) must error without unbounded memory growth.
	chunk := "data: " + strings.Repeat("a", 64*1024) + "\n"
	oversized := strings.Repeat(chunk, (mcpMaxSSEResponseSize/(64*1024))+4)
	if _, err := readMCPSSE(strings.NewReader(oversized), "1"); err == nil {
		t.Fatalf("expected error for oversized MCP SSE stream")
	}

	// Duplicate pagination cursor must terminate with an error instead of infinite loop.
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" || len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if req.Method == "initialize" {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{"protocolVersion":"2025-03-26","capabilities":{}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{"tools":[{"name":"echo"}],"nextCursor":"stuck-cursor"}}`))
	}))
	defer srv.Close()

	// Exercise actual listMCPTools pagination logic via a local client with an allowlisted httptest proxy/server.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, srv.URL, r.Body)
		req.Header = r.Header.Clone()
		resp, err := srv.Client().Do(req)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxy.Close()

	s := &server{
		config: Config{
			AllowedMCPHosts: func() string { return "http://mcp.cycle.example" },
			EgressProxy:     func() string { return proxy.URL },
		},
	}
	_, err := s.listMCPTools(t.Context(), aistudio.MCPServer{Name: "cycle", URL: "http://mcp.cycle.example/mcp"})
	if err == nil || !strings.Contains(err.Error(), "duplicate pagination cursor") {
		t.Fatalf("expected duplicate pagination cursor error from listMCPTools, got %v", err)
	}
	if calls.Load() > 5 {
		t.Fatalf("expected listMCPTools to stop immediately on duplicate cursor, got %d HTTP calls", calls.Load())
	}
}

func TestGeminiCacheTTLCapAndMemoryEviction(t *testing.T) {
	now := time.Now().UTC()
	if _, _, err := (geminiCacheRequest{TTL: "87600h"}).expiration(now); err == nil {
		t.Fatalf("expected error for ttl exceeding max TTL")
	}
	if _, _, err := (geminiCacheRequest{ExpireTime: now.Add(30 * 24 * time.Hour).Format(time.RFC3339)}).expiration(now); err == nil {
		t.Fatalf("expected error for expireTime exceeding max TTL")
	}
	if _, ok, err := (geminiCacheRequest{TTL: "24h"}).expiration(now); err != nil || !ok {
		t.Fatalf("expected valid 24h ttl to succeed, ok=%v err=%v", ok, err)
	}

	caches := newGeminiCaches()
	for i := range geminiCacheMaxItems + 5 {
		caches.add(&geminiCache{
			name:      fmt.Sprintf("cachedContents/item-%03d", i),
			model:     "gemini-3.8-flash",
			created:   now.Add(time.Duration(i) * time.Second),
			updated:   now,
			expires:   now.Add(time.Hour),
			sizeBytes: 1024,
		})
	}
	if got := len(caches.items); got > geminiCacheMaxItems {
		t.Fatalf("expected at most %d cached items, got %d", geminiCacheMaxItems, got)
	}
	if _, ok := caches.get("cachedContents/item-000"); ok {
		t.Fatalf("expected oldest cache item-000 to be evicted")
	}
	if _, ok := caches.get(fmt.Sprintf("cachedContents/item-%03d", geminiCacheMaxItems+4)); !ok {
		t.Fatalf("expected newest cache item to remain")
	}
}

func TestInteractionWebhookMaxURIs(t *testing.T) {
	uris := make([]string, interactionWebhookMaxURIs+1)
	for i := range uris {
		uris[i] = fmt.Sprintf("https://hooks.trusted.example/cb/%d", i)
	}
	validator := outboundValidator{
		kind:             "webhook",
		configKey:        "allowed_webhook_hosts",
		allowlist:        ParseOutboundAllowlist("hooks.trusted.example"),
		requireAllowlist: true,
		allowRedirects:   false,
		lookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
	}
	cfg := interactionWebhookConfig{URIs: uris}
	if err := cfg.validate(t.Context(), true, validator); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("expected max URIs validation error, got %v", err)
	}
}

