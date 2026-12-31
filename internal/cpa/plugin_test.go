package cpa_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/cpa"
	"github.com/Mag1cFall/AIStudio2API/internal/pluginabi"
	"github.com/Mag1cFall/AIStudio2API/internal/pluginapi"
	"github.com/Mag1cFall/AIStudio2API/internal/waa"
)

func TestPluginLifecycleAndCapabilities(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)
	var hostCallsMu sync.Mutex
	var hostCalls []string
	p := cpa.NewPlugin(func(method string, payload []byte) ([]byte, error) {
		hostCallsMu.Lock()
		hostCalls = append(hostCalls, method)
		hostCallsMu.Unlock()
		return json.Marshal(pluginabi.Envelope{
			OK:     true,
			Result: json.RawMessage(`{}`),
		})
	})
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
	}()

	cfgYAML := []byte("data_dir: " + tmpDir + "\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\n")
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    cfgYAML,
		"schema_version": pluginabi.SchemaVersion,
	})

	// 1. plugin.register
	regRes, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq)
	if err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}
	regJSON, _ := json.Marshal(regRes)
	if !strings.Contains(string(regJSON), `"Name":"aistudio2api"`) {
		t.Fatalf("unexpected registration metadata: %s", string(regJSON))
	}
	if !strings.Contains(string(regJSON), `"Logo":"https://www.gstatic.com/lamda/images/gemini_sparkle_v002_d4735304ff6292a690345.svg"`) {
		t.Fatalf("missing expected logo in registration metadata: %s", string(regJSON))
	}
	if !strings.Contains(string(regJSON), `"executor":true`) || !strings.Contains(string(regJSON), `"auth_provider":true`) {
		t.Fatalf("missing expected capabilities: %s", string(regJSON))
	}
	if !strings.Contains(string(regJSON), `"request_lifecycle_plugin":false`) {
		t.Fatalf("expected request_lifecycle_plugin=false to avoid per-request no-op CGO RPC: %s", string(regJSON))
	}

	// 2. auth.identifier & auth.parse
	authIDRes, err := p.HandleMethod(pluginabi.MethodAuthIdentifier, nil)
	if err != nil {
		t.Fatalf("auth.identifier failed: %v", err)
	}
	authIDJSON, _ := json.Marshal(authIDRes)
	if !strings.Contains(string(authIDJSON), `"identifiers":["aistudio2api"]`) || strings.Contains(string(authIDJSON), `"identifiers":["aistudio2api","aistudio"`) {
		t.Fatalf("expected single primary identifier in auth.identifier, got: %s", string(authIDJSON))
	}

	// Unrelated provider should return Handled: false
	unrelatedParseReq, _ := json.Marshal(pluginapi.AuthParseRequest{
		Provider: "openai",
		FileName: "openai-key.json",
		RawJSON:  []byte(`{"type":"openai"}`),
	})
	unrelatedRes, err := p.HandleMethod(pluginabi.MethodAuthParse, unrelatedParseReq)
	if err != nil {
		t.Fatalf("auth.parse unrelated failed: %v", err)
	}
	if unrelatedRes.(pluginapi.AuthParseResponse).Handled {
		t.Fatalf("expected Handled=false for unrelated provider")
	}

	// Matching aistudio2api auth file
	matchingParseReq, _ := json.Marshal(pluginapi.AuthParseRequest{
		Provider: "aistudio2api",
		FileName: "aistudio2api-user@example.com.json",
		RawJSON:  []byte(`{"type":"aistudio2api","account_id":"user@example.com","tier":"PRO"}`),
	})
	matchingRes, err := p.HandleMethod(pluginabi.MethodAuthParse, matchingParseReq)
	if err != nil {
		t.Fatalf("auth.parse matching failed: %v", err)
	}
	parsedAuth := matchingRes.(pluginapi.AuthParseResponse)
	if !parsedAuth.Handled || parsedAuth.Auth.Provider != "aistudio2api" || parsedAuth.Auth.Attributes["account_id"] != "user@example.com" {
		t.Fatalf("unexpected parsed auth: %+v", parsedAuth)
	}

	// 3. model.static & model.for_auth & model.route
	staticRes, err := p.HandleMethod(pluginabi.MethodModelStatic, []byte(`{}`))
	if err != nil {
		t.Fatalf("model.static failed: %v", err)
	}
	modelResp := staticRes.(pluginapi.ModelResponse)
	if modelResp.Provider != "aistudio2api" || len(modelResp.Models) == 0 {
		t.Fatalf("expected non-empty models from model.static, got: %+v", modelResp)
	}
	hasPrefixed := false
	hasUnprefixed := false
	for _, m := range modelResp.Models {
		if m.ID == "gemini-3.1-pro-preview" {
			hasUnprefixed = true
		}
		if strings.HasPrefix(m.ID, "aistudio/") {
			hasPrefixed = true
		}
	}
	if !hasUnprefixed || hasPrefixed {
		t.Fatalf("expected unprefixed gemini-3.1-pro-preview without duplicate aistudio/* prefix in catalog")
	}

	routeReq, _ := json.Marshal(pluginapi.ModelRouteRequest{
		RequestedModel: "aistudio/gemini-3.1-pro-preview",
		Body:           []byte(`{"model":"aistudio/gemini-3.1-pro-preview","messages":[{"role":"user","content":"hi"}]}`),
	})
	routeRes, err := p.HandleMethod(pluginabi.MethodModelRoute, routeReq)
	if err != nil {
		t.Fatalf("model.route failed: %v", err)
	}
	rResp := routeRes.(pluginapi.ModelRouteResponse)
	if !rResp.Handled || rResp.TargetKind != pluginapi.ModelRouteTargetSelf || rResp.TargetModel != "gemini-3.1-pro-preview" {
		t.Fatalf("unexpected model.route response: %+v", rResp)
	}

	// 4. scheduler.pick
	schedReq, _ := json.Marshal(pluginapi.SchedulerPickRequest{
		Provider: "aistudio2api",
		Model:    "gemini-3.1-pro-preview",
		Candidates: []pluginapi.SchedulerAuthCandidate{
			{
				ID:         "aistudio2api-user@example.com.json",
				Provider:   "aistudio2api",
				Status:     "active",
				Attributes: map[string]string{"provider": "aistudio2api", "account_id": "user@example.com"},
			},
		},
	})
	schedRes, err := p.HandleMethod(pluginabi.MethodSchedulerPick, schedReq)
	if err != nil {
		t.Fatalf("scheduler.pick failed: %v", err)
	}
	sResp := schedRes.(pluginapi.SchedulerPickResponse)
	if !sResp.Handled {
		t.Fatalf("expected scheduler.pick Handled=true, got: %+v", sResp)
	}

	// 5. quota.describe & quota.fetch
	qDesc, err := p.HandleMethod(pluginabi.MethodQuotaDescribe, nil)
	if err != nil {
		t.Fatalf("quota.describe failed: %v", err)
	}
	if !qDesc.(pluginapi.QuotaDescribeResponse).SupportsReset {
		t.Fatalf("expected SupportsReset=true")
	}

	qFetch, err := p.HandleMethod(pluginabi.MethodQuotaFetch, []byte(`{"provider":"aistudio2api"}`))
	if err != nil {
		t.Fatalf("quota.fetch failed: %v", err)
	}
	if qFetch.(pluginapi.QuotaFetchResponse).Subscription == nil {
		t.Fatalf("expected Subscription in quota.fetch")
	}

	// 6. management.register & management.handle (Web UI & Status API)
	mgmtReg, err := p.HandleMethod(pluginabi.MethodManagementRegister, nil)
	if err != nil {
		t.Fatalf("management.register failed: %v", err)
	}
	mgmtRegJSON, _ := json.Marshal(mgmtReg)
	if !strings.Contains(string(mgmtRegJSON), `"/accounts"`) {
		t.Fatalf("missing resource route in management.register: %s", string(mgmtRegJSON))
	}

	uiReq, _ := json.Marshal(pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/resource/plugins/aistudio2api/accounts",
	})
	uiRes, err := p.HandleMethod(pluginabi.MethodManagementHandle, uiReq)
	if err != nil {
		t.Fatalf("management.handle UI failed: %v", err)
	}
	uiResp := uiRes.(pluginapi.ManagementResponse)
	if uiResp.StatusCode != http.StatusOK || !strings.Contains(string(uiResp.Body), "启动本机 Chrome 隔离登录") || !strings.Contains(string(uiResp.Body), "隔离重登") {
		t.Fatalf("unexpected UI response: status=%d len=%d", uiResp.StatusCode, len(uiResp.Body))
	}
	if strings.Contains(string(uiResp.Body), "无痕重登") {
		t.Fatalf("resource UI page must use 隔离重登 instead of 无痕重登")
	}
	if strings.Contains(string(uiResp.Body), "autologin") || strings.Contains(string(uiResp.Body), "URLSearchParams(window.location.search)") {
		t.Fatalf("resource UI page must not auto-trigger actions or read credentials from URL query parameters")
	}

	resStatusReq, _ := json.Marshal(pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/resource/plugins/aistudio2api/accounts",
		Query:  map[string][]string{"view": {"status"}},
	})
	resStatusRes, err := p.HandleMethod(pluginabi.MethodManagementHandle, resStatusReq)
	if err != nil {
		t.Fatalf("management.handle resource with query failed: %v", err)
	}
	resStatusResp := resStatusRes.(pluginapi.ManagementResponse)
	if resStatusResp.StatusCode != http.StatusOK || !strings.Contains(resStatusResp.Headers.Get("Content-Type"), "text/html") || strings.Contains(string(resStatusResp.Body), `"waa_backend":"spidermonkey"`) {
		t.Fatalf("expected static HTML only on /v0/resource/plugins/..., got content-type=%q", resStatusResp.Headers.Get("Content-Type"))
	}
	statusReq, _ := json.Marshal(pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/management/aistudio2api/status",
	})
	statusRes, err := p.HandleMethod(pluginabi.MethodManagementHandle, statusReq)
	if err != nil {
		t.Fatalf("management.handle status failed: %v", err)
	}
	statusResp := statusRes.(pluginapi.ManagementResponse)
	if statusResp.StatusCode != http.StatusOK || !strings.Contains(string(statusResp.Body), `"waa_backend":"spidermonkey"`) || !strings.Contains(string(statusResp.Body), `"chrome_available"`) {
		t.Fatalf("unexpected status response: %s", string(statusResp.Body))
	}

	t.Setenv("AISTUDIO2API_NO_AUTO_BROWSER", "1")
	startRes, err := p.HandleMethod(pluginabi.MethodAuthLoginStart, []byte(`{"provider":"aistudio2api","base_url":"http://127.0.0.1:8317/v8/management/oauth/callback"}`))
	if err != nil {
		t.Fatalf("auth.login_start failed: %v", err)
	}
	startResp := startRes.(pluginapi.AuthLoginStartResponse)
	if startResp.URL != "http://127.0.0.1:8317/v0/resource/plugins/aistudio2api/accounts" {
		t.Fatalf("expected valid full URL in AuthLoginStartResponse, got %q", startResp.URL)
	}
}

func TestAuthFileDisabledSyncOnServiceStopAndShutdown(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)
	authDir := filepath.Join(tmpHome, ".cli-proxy-api")
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		t.Fatalf("mkdir authDir: %v", err)
	}
	dataDir := filepath.Join(tmpHome, ".aistudio2api")
	authFilePath := filepath.Join(authDir, "aistudio2api-testuser@gmail.com.json")
	initialPayload := `{
		"type": "aistudio2api",
		"provider": "aistudio2api",
		"account_id": "testuser@gmail.com",
		"email": "testuser@gmail.com",
		"label": "testuser@gmail.com",
		"disabled": true,
		"storage_state": {
			"cookies": [
				{"name": "SAPISID", "value": "test-sapisid-val", "domain": ".google.com", "path": "/", "secure": true, "sameSite": "None"},
				{"name": "__Secure-1PSID", "value": "test-1psid-val", "domain": ".google.com", "path": "/", "secure": true, "sameSite": "None"},
				{"name": "__Secure-3PSID", "value": "test-3psid-val", "domain": ".google.com", "path": "/", "secure": true, "sameSite": "None"},
				{"name": "SID", "value": "test-sid-val", "domain": ".google.com", "path": "/", "sameSite": "Lax"}
			],
			"origins": []
		}
	}`
	if err := os.WriteFile(authFilePath, []byte(initialPayload), 0o600); err != nil {
		t.Fatalf("write initial auth file: %v", err)
	}

	p := cpa.NewPlugin(nil)
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, []byte(`{}`))
	}()

	cfgYAML := []byte("data_dir: \"" + filepath.ToSlash(dataDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: true\n")
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    cfgYAML,
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}
	// Simulate auto_start=true runtime state for startup sync test
	cfgYAMLAuto := []byte("data_dir: \"" + filepath.ToSlash(dataDir) + "\"\nwaa_backend: spidermonkey\nauto_start: true\nsync_auth_files: true\n")
	regReqAuto, _ := json.Marshal(map[string]any{
		"config_yaml":    cfgYAMLAuto,
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginReconfigure, regReqAuto); err != nil {
		t.Fatalf("plugin.reconfigure failed: %v", err)
	}

	// 1. Parse auth during startup window -> should import account as enabled and flip disabled=false on disk
	parseReq, _ := json.Marshal(pluginapi.AuthParseRequest{
		FileName: "aistudio2api-testuser@gmail.com.json",
		RawJSON:  []byte(initialPayload),
	})
	parseRes, err := p.HandleMethod(pluginabi.MethodAuthParse, parseReq)
	if err != nil {
		t.Fatalf("auth.parse failed: %v", err)
	}
	parseResp := parseRes.(pluginapi.AuthParseResponse)
	if !parseResp.Handled || parseResp.Auth.Disabled {
		t.Fatalf("expected auth to be enabled on plugin startup, got Disabled=%v", parseResp.Auth.Disabled)
	}

	checkDiskDisabled := func(wantDisabled bool, wantStopped bool, step string) {
		t.Helper()
		raw, err := os.ReadFile(authFilePath)
		if err != nil {
			t.Fatalf("%s: read auth file: %v", step, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%s: unmarshal auth file: %v", step, err)
		}
		gotDisabled, _ := doc["disabled"].(bool)
		gotStopped, _ := doc["service_stopped"].(bool)
		if gotDisabled != wantDisabled || gotStopped != wantStopped {
			t.Fatalf("%s: disk auth file disabled=%v service_stopped=%v, want disabled=%v service_stopped=%v", step, gotDisabled, gotStopped, wantDisabled, wantStopped)
		}
	}
	checkDiskDisabled(false, false, "after startup auth.parse")

	// 2. Stop service via management API -> should mark disk auth file disabled=true, service_stopped=true
	stopReq, _ := json.Marshal(pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/aistudio2api/service/stop",
	})
	if _, err := p.HandleMethod(pluginabi.MethodManagementHandle, stopReq); err != nil {
		t.Fatalf("service/stop failed: %v", err)
	}
	checkDiskDisabled(true, true, "after service/stop")

	// 3. Re-enable plugin (reconfigure with auto_start=true) -> should restore disabled=false, service_stopped=false
	if _, err := p.HandleMethod(pluginabi.MethodPluginReconfigure, regReqAuto); err != nil {
		t.Fatalf("plugin.reconfigure failed: %v", err)
	}
	checkDiskDisabled(false, false, "after plugin reconfigure/enable")

	// 4. Quiesce/Shutdown plugin -> should mark disk auth file disabled=true, service_stopped=true
	if _, err := p.HandleMethod(pluginabi.MethodPluginQuiesce, []byte(`{}`)); err != nil {
		t.Fatalf("plugin.quiesce failed: %v", err)
	}
	checkDiskDisabled(true, true, "after plugin.quiesce")
}

func TestSpiderMonkeyBotGuardVMIntegration(t *testing.T) {
	// Verify that the embedded SpiderMonkey C++ engine initializes the Firefox DOM, loads a BotGuard VM, and produces a WAA proof snapshot
	rt, err := waa.NewRuntime(t.Context(), waa.Options{
		Challenge: waa.Challenge{
			InterpreterHash: "test_hash",
			Program:         "test_program_bytes",
			GlobalName:      "_bg_test",
		},
		Interpreter: `window._bg_test = { a: function(prog, cb) { cb(function(deliver) { deliver("spidermonkey_waa_proof_" + prog); }, function(){}); } };`,
	})
	if err != nil {
		t.Fatalf("waa.NewRuntime failed: %v", err)
	}
	defer rt.Close()

	proof, err := rt.Proof(t.Context(), "sha256_digest", "hello world")
	if err != nil {
		t.Fatalf("rt.Snapshot failed: %v", err)
	}
	if proof != "spidermonkey_waa_proof_test_program_bytes" {
		t.Fatalf("unexpected WAA proof from SpiderMonkey: %q", proof)
	}
}

func TestBuiltDynamicLibraryExists(t *testing.T) {
	dylibPath := strings.TrimSpace(os.Getenv("CPA_PLUGIN_LIB_PATH"))
	if dylibPath == "" {
		ext := ".so"
		switch runtime.GOOS {
		case "darwin":
			ext = ".dylib"
		case "windows":
			ext = ".dll"
		}
		dylibPath = filepath.Join("..", "..", "dist", "plugins", runtime.GOOS, runtime.GOARCH, "aistudio2api"+ext)
	}
	info, err := os.Stat(dylibPath)
	if err != nil {
		t.Skipf("shared library not found at %s: %v", dylibPath, err)
	}
	if info.Size() < 10*1024*1024 {
		t.Fatalf("expected static-linked SpiderMonkey shared library > 10MB, got %d bytes", info.Size())
	}
}

func TestDefaultUpstreamChannelsAndStreamedCallUnaryFallback(t *testing.T) {
	_, appCfg, err := cpa.ParsePluginConfig([]byte(`{}`))
	if err != nil {
		t.Fatalf("ParsePluginConfig failed: %v", err)
	}
	if len(appCfg.UpstreamChannels) != 1 || appCfg.UpstreamChannels[0] != "playground" {
		t.Fatalf("expected default UpstreamChannels=[\"playground\"], got %#v", appCfg.UpstreamChannels)
	}

	// Verify BuildGenerationDisabled detects PROXY_GENERATION_DISABLED errors for unary fallback
	disabledErr := &aistudio.RPCError{
		Method:     "ProxyStreamedCall",
		StatusCode: http.StatusBadRequest,
		Code:       3,
		Message:    "PROXY_GENERATION_DISABLED: streamGenerateContent is not supported",
	}
	if !aistudio.BuildGenerationDisabled(disabledErr) {
		t.Fatalf("expected BuildGenerationDisabled=true for %v", disabledErr)
	}

	// Verify embedded webui.html serves cleanly with the account lock conflict diagnostic
	p := cpa.NewPlugin(nil)
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
	}()
	uiReq, _ := json.Marshal(pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/resource/plugins/aistudio2api/accounts",
	})
	uiRes, err := p.HandleMethod(pluginabi.MethodManagementHandle, uiReq)
	if err != nil {
		t.Fatalf("webui management handle failed: %v", err)
	}
	uiResp := uiRes.(pluginapi.ManagementResponse)
	if uiResp.StatusCode != http.StatusOK || !strings.Contains(string(uiResp.Body), "进程锁冲突 (多端共用)") {
		t.Fatalf("unexpected webui response status=%d len=%d", uiResp.StatusCode, len(uiResp.Body))
	}
}

func TestExcludedModelsAndAliasPreservation(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)
	_ = os.MkdirAll(filepath.Join(tmpDir, ".cli-proxy-api"), 0o700)
	accDir := filepath.Join(tmpDir, "accounts", "test@example.com")
	_ = os.MkdirAll(accDir, 0o700)
	_ = os.WriteFile(filepath.Join(accDir, "account.json"), []byte(`{"label":"test@example.com","enabled":true,"locale":"en-US","timezone":"Asia/Tokyo"}`), 0o600)
	_ = os.WriteFile(filepath.Join(accDir, "storage-state.json"), []byte(`{"cookies":[{"name":"SAPISID","value":"123","domain":".google.com","path":"/","expires":-1},{"name":"__Secure-1PSID","value":"456","domain":".google.com","path":"/","expires":-1}]}`), 0o600)
	p := cpa.NewPlugin(nil)
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
	}()

	cfgYAML := []byte("data_dir: " + tmpDir + "\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: true\nmodel_mapping: my-custom-pro=gemini-3.1-pro-preview\n")
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    cfgYAML,
		"schema_version": pluginabi.SchemaVersion,
	})
	regRes, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq)
	if err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}
	regJSON, _ := json.Marshal(regRes)
	if !strings.Contains(string(regJSON), `"executor_model_scope":"oauth"`) {
		t.Fatalf("expected executor_model_scope=oauth, got %s", string(regJSON))
	}

	rawCred := []byte(`{
		"type": "aistudio2api",
		"account_id": "test@example.com",
		"tier": "Pro",
		"prefix": "ais",
		"priority": 10,
		"weight": 5,
		"note": "work account",
		"excluded_models": ["gemini-3.8-flash*"],
		"model_aliases": {"fast": "gemini-3.1-pro-preview"}
	}`)
	parseReq, _ := json.Marshal(pluginapi.AuthParseRequest{
		Provider: "aistudio2api",
		FileName: "aistudio2api-test@example.com.json",
		RawJSON:  rawCred,
	})
	parseRes, err := p.HandleMethod(pluginabi.MethodAuthParse, parseReq)
	if err != nil {
		t.Fatalf("auth.parse failed: %v", err)
	}
	parsed := parseRes.(pluginapi.AuthParseResponse)
	if !parsed.Handled || parsed.Auth.Prefix != "ais" {
		t.Fatalf("expected Handled=true and Prefix=ais, got %+v", parsed)
	}
	if parsed.Auth.Metadata["note"] != "work account" {
		t.Fatalf("expected Metadata[note] preserved, got %#v", parsed.Auth.Metadata)
	}
	if !strings.Contains(string(parsed.Auth.StorageJSON), `"excluded_models"`) || !strings.Contains(string(parsed.Auth.StorageJSON), `"model_aliases"`) {
		t.Fatalf("expected StorageJSON to preserve excluded_models and model_aliases, got %s", string(parsed.Auth.StorageJSON))
	}

	// Mapped alias should appear in catalog and route to target model
	routeAliasReq, _ := json.Marshal(pluginapi.ModelRouteRequest{
		RequestedModel: "my-custom-pro",
	})
	routeAliasRes, err := p.HandleMethod(pluginabi.MethodModelRoute, routeAliasReq)
	if err != nil {
		t.Fatalf("model.route alias failed: %v", err)
	}
	aliasRoute := routeAliasRes.(pluginapi.ModelRouteResponse)
	if !aliasRoute.Handled || aliasRoute.TargetModel != "gemini-3.1-pro-preview" {
		t.Fatalf("expected my-custom-pro routed to gemini-3.1-pro-preview, got %+v", aliasRoute)
	}

	// Excluded model on account should not be hijacked by model.route
	routeExclReq, _ := json.Marshal(pluginapi.ModelRouteRequest{
		RequestedModel: "gemini-3.8-flash",
	})
	routeExclRes, err := p.HandleMethod(pluginabi.MethodModelRoute, routeExclReq)
	if err != nil {
		t.Fatalf("model.route excluded failed: %v", err)
	}
	if routeExclRes.(pluginapi.ModelRouteResponse).Handled {
		t.Fatalf("expected Handled=false for excluded model gemini-3.8-flash")
	}

	// Re-register/reconfigure with existing account in runtime must not deadlock
	reconfRes, err := p.HandleMethod(pluginabi.MethodPluginReconfigure, regReq)
	if err != nil || reconfRes == nil {
		t.Fatalf("plugin.reconfigure with existing account failed: %v", err)
	}
}

func TestProxyPasswordPreservationExecutorGuardAndCustomAuthDir(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)
	fallbackAuthDir := filepath.Join(tmpDir, ".cli-proxy-api")
	if err := os.MkdirAll(fallbackAuthDir, 0o700); err != nil {
		t.Fatalf("mkdir fallback auth dir: %v", err)
	}
	dataDir := filepath.Join(tmpDir, "data")
	customAuthDir := filepath.Join(tmpDir, "custom-host-auths")
	if err := os.MkdirAll(customAuthDir, 0o700); err != nil {
		t.Fatalf("mkdir custom auth dir: %v", err)
	}
	accDir := filepath.Join(dataDir, "accounts", "proxyuser@gmail.com")
	if err := os.MkdirAll(accDir, 0o700); err != nil {
		t.Fatalf("mkdir account dir: %v", err)
	}
	_ = os.WriteFile(filepath.Join(accDir, "account.json"), []byte(`{"label":"proxyuser@gmail.com","enabled":true,"proxy":"http://alice:super-secret-pass@127.0.0.1:7890","locale":"en-US","timezone":"America/Los_Angeles"}`), 0o600)
	_ = os.WriteFile(filepath.Join(accDir, "storage-state.json"), []byte(`{"cookies":[{"name":"SAPISID","value":"sapisid-val","domain":".google.com","path":"/","secure":true,"sameSite":"None","expires":-1},{"name":"__Secure-1PSID","value":"1psid-val","domain":".google.com","path":"/","secure":true,"sameSite":"None","expires":-1},{"name":"__Secure-3PSID","value":"3psid-val","domain":".google.com","path":"/","secure":true,"sameSite":"None","expires":-1},{"name":"SID","value":"sid-val","domain":".google.com","path":"/","sameSite":"Lax","expires":-1}],"origins":[]}`), 0o600)

	p := cpa.NewPlugin(nil)
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, []byte(`{}`))
	}()

	cfgYAML := []byte("data_dir: \"" + filepath.ToSlash(dataDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: true\n")
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    cfgYAML,
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}
	// plugin.register must NOT write into fallback ~/.cli-proxy-api before Host.AuthDir is received.
	if _, err := os.Stat(filepath.Join(fallbackAuthDir, "aistudio2api-proxyuser@gmail.com.json")); !os.IsNotExist(err) {
		t.Fatalf("plugin.register unexpectedly wrote into fallback ~/.cli-proxy-api before Host.AuthDir was reported")
	}

	// 1. Report custom Host.AuthDir via static models call
	staticReq, _ := json.Marshal(pluginapi.StaticModelRequest{
		Host: pluginapi.HostConfigSummary{AuthDir: customAuthDir},
	})
	if _, err := p.HandleMethod(pluginabi.MethodModelStatic, staticReq); err != nil {
		t.Fatalf("model.static failed: %v", err)
	}

	// 2. Verify GET /accounts redacts proxy password in response
	listReq, _ := json.Marshal(pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/management/aistudio2api/accounts",
	})
	listRes, err := p.HandleMethod(pluginabi.MethodManagementHandle, listReq)
	if err != nil {
		t.Fatalf("management list accounts failed: %v", err)
	}
	listMgmt := listRes.(pluginapi.ManagementResponse)
	if strings.Contains(string(listMgmt.Body), "super-secret-pass") {
		t.Fatalf("GET /accounts leaked cleartext proxy password: %s", string(listMgmt.Body))
	}

	// Sync to custom Host.AuthDir and verify real proxy password is saved on disk
	syncReq, _ := json.Marshal(pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/aistudio2api/accounts/sync-auth",
	})
	if _, err := p.HandleMethod(pluginabi.MethodManagementHandle, syncReq); err != nil {
		t.Fatalf("sync-auth failed: %v", err)
	}
	customAuthFile := filepath.Join(customAuthDir, "aistudio2api-proxyuser@gmail.com.json")
	rawAuth, err := os.ReadFile(customAuthFile)
	if err != nil {
		t.Fatalf("expected auth file in custom Host.AuthDir %s: %v", customAuthFile, err)
	}
	if !strings.Contains(string(rawAuth), "http://alice:super-secret-pass@127.0.0.1:7890") {
		t.Fatalf("expected custom auth file to retain real proxy password, got: %s", string(rawAuth))
	}
	// 3. Toggle account enabled without sending proxy (and then with redacted xxxxx proxy) -> must preserve real password
	for _, payload := range []map[string]any{
		{"account_id": "proxyuser@gmail.com", "enabled": false},
		{"account_id": "proxyuser@gmail.com", "enabled": false, "proxy": "http://alice:xxxxx@127.0.0.1:7890"},
	} {
		updBody, _ := json.Marshal(payload)
		updReq, _ := json.Marshal(pluginapi.ManagementRequest{
			Method: http.MethodPost,
			Path:   "/v0/management/aistudio2api/accounts/update",
			Body:   updBody,
		})
		updRes, uErr := p.HandleMethod(pluginabi.MethodManagementHandle, updReq)
		if uErr != nil {
			t.Fatalf("management update failed: %v", uErr)
		}
		updMgmt := updRes.(pluginapi.ManagementResponse)
		if updMgmt.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 OK on update, got %d: %s", updMgmt.StatusCode, string(updMgmt.Body))
		}
		if strings.Contains(string(updMgmt.Body), "super-secret-pass") {
			t.Fatalf("management update response leaked cleartext proxy password: %s", string(updMgmt.Body))
		}
	}

	rt, err := p.Runtime()
	if err != nil {
		t.Fatalf("p.Runtime() failed: %v", err)
	}
	accs, err := rt.Admin.Accounts(t.Context())
	if err != nil || len(accs) != 1 {
		t.Fatalf("expected 1 account, got %d (err=%v)", len(accs), err)
	}
	if accs[0].Proxy != "http://alice:super-secret-pass@127.0.0.1:7890" {
		t.Fatalf("real proxy password was clobbered: got %q", accs[0].Proxy)
	}

	// 4. Verify /api/* routes are blocked on executor.http_request
	execHTTPReq, _ := json.Marshal(pluginapi.ExecutorHTTPRequest{
		Method:      http.MethodGet,
		URL:         "/api/accounts",
		StorageJSON: rawAuth,
	})
	execHTTPRes, err := p.HandleMethod(pluginabi.MethodExecutorHTTPRequest, execHTTPReq)
	if err != nil {
		t.Fatalf("executor.http_request returned unexpected error: %v", err)
	}
	if execHTTPRes.(pluginapi.ExecutorHTTPResponse).StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for /api/accounts on executor.http_request, got %d", execHTTPRes.(pluginapi.ExecutorHTTPResponse).StatusCode)
	}

	// 5. Verify live reload updates model_aliases and routing_strategy on existing runtime
	reloadYAML := []byte("data_dir: \"" + filepath.ToSlash(dataDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: true\nrouting_strategy: fill-first\nmodel_aliases: \"live-alias=gemini-3.8-flash\"\n")
	reloadReq, _ := json.Marshal(map[string]any{
		"config_yaml":    reloadYAML,
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginReconfigure, reloadReq); err != nil {
		t.Fatalf("plugin.reconfigure failed: %v", err)
	}
	routeLiveReq, _ := json.Marshal(pluginapi.ModelRouteRequest{RequestedModel: "live-alias"})
	routeLiveRes, err := p.HandleMethod(pluginabi.MethodModelRoute, routeLiveReq)
	if err != nil {
		t.Fatalf("model.route live-alias failed: %v", err)
	}
	liveRoute := routeLiveRes.(pluginapi.ModelRouteResponse)
	if !liveRoute.Handled || liveRoute.TargetModel != "gemini-3.8-flash" {
		t.Fatalf("expected live-alias routed to gemini-3.8-flash after reconfigure, got %+v", liveRoute)
	}
}

func TestPrefixedModelRouteUsesProviderWhenAvailableAndApplyLiveConfigSyncsHedgeAndCapacity(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)
	t.Setenv("AISTUDIO2API_DATA_DIR", tmpDir)

	p := cpa.NewPlugin(nil)
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
	}()

	// 1. Calls p.Runtime() BEFORE plugin.register / plugin.reconfigure
	rt, err := p.Runtime()
	if err != nil {
		t.Fatalf("p.Runtime() before register/reconfigure failed: %v", err)
	}

	initialAuto, initialAfter, _ := rt.HedgeSettings()
	if !initialAuto || initialAfter != 0 {
		t.Fatalf("expected initial default hedgeAuto=true, hedgeAfter=0, got auto=%v after=%v", initialAuto, initialAfter)
	}
	if initialTarget := rt.WarmWorkerTarget(); initialTarget != 2 {
		t.Fatalf("expected initial default WarmWorkerTarget=2, got %d", initialTarget)
	}

	// 2. Calls plugin.reconfigure with updated hedge (including duration suffix) and capacity settings
	reconfYAML := []byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nmodel_prefix: \"AIStudio/\"\nfirst_event_hedge: \"6s\"\nfirst_event_hedge_models: \"gemini-4-argon,gemini-3.8-flash\"\nwarm_workers: 7\nmax_active_workers: 7\nper_account_concurrency: 3\n")
	reconfReq, _ := json.Marshal(map[string]any{
		"config_yaml":    reconfYAML,
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginReconfigure, reconfReq); err != nil {
		t.Fatalf("plugin.reconfigure failed: %v", err)
	}

	// 3. Verifies rt.HedgeSettings() and rt.WarmWorkerTarget()
	hedgeAuto, hedgeAfter, hedgeModels := rt.HedgeSettings()
	if hedgeAuto {
		t.Fatalf("expected hedgeAuto=false after reconfigure, got true")
	}
	if hedgeAfter != 6*time.Second {
		t.Fatalf("expected hedgeAfter=6s after reconfigure, got %v", hedgeAfter)
	}
	hasArgon := false
	hasFlash := false
	for _, m := range hedgeModels {
		if m == "gemini-4-argon" {
			hasArgon = true
		}
		if m == "gemini-3.8-flash" {
			hasFlash = true
		}
	}
	if !hasArgon || !hasFlash {
		t.Fatalf("expected hedgeModels to contain gemini-4-argon and gemini-3.8-flash, got: %v", hedgeModels)
	}

	if target := rt.WarmWorkerTarget(); target != 7 {
		t.Fatalf("expected WarmWorkerTarget=7 after reconfigure, got %d", target)
	}

	// 4. Verifies model.route for "AIStudio/gemini-4-argon" with AvailableProviders: []string{"aistudio2api"}
	routeWithProviderReq, _ := json.Marshal(pluginapi.ModelRouteRequest{
		RequestedModel:     "AIStudio/gemini-4-argon",
		AvailableProviders: []string{"aistudio2api"},
		Body:               []byte(`{"model":"AIStudio/gemini-4-argon","messages":[{"role":"user","content":"hi"}]}`),
	})
	routeRes, err := p.HandleMethod(pluginabi.MethodModelRoute, routeWithProviderReq)
	if err != nil {
		t.Fatalf("model.route with provider failed: %v", err)
	}
	rResp, ok := routeRes.(pluginapi.ModelRouteResponse)
	if !ok {
		t.Fatalf("expected ModelRouteResponse, got %#v", routeRes)
	}
	if !rResp.Handled {
		t.Fatalf("expected model.route with provider Handled=true, got: %+v", rResp)
	}
	if rResp.TargetKind != pluginapi.ModelRouteTargetProvider {
		t.Fatalf("expected TargetKind=%v, got %v", pluginapi.ModelRouteTargetProvider, rResp.TargetKind)
	}
	if rResp.Target != "aistudio2api" {
		t.Fatalf("expected Target=aistudio2api, got %q", rResp.Target)
	}
	if rResp.TargetModel != "gemini-4-argon" {
		t.Fatalf("expected TargetModel=gemini-4-argon, got %q", rResp.TargetModel)
	}

	// 5. Verifies model.route for "AIStudio/gemini-4-argon" with AvailableProviders: nil
	routeWithoutProviderReq, _ := json.Marshal(pluginapi.ModelRouteRequest{
		RequestedModel:     "AIStudio/gemini-4-argon",
		AvailableProviders: nil,
		Body:               []byte(`{"model":"AIStudio/gemini-4-argon","messages":[{"role":"user","content":"hi"}]}`),
	})
	routeNoRes, err := p.HandleMethod(pluginabi.MethodModelRoute, routeWithoutProviderReq)
	if err != nil {
		t.Fatalf("model.route without provider failed: %v", err)
	}
	rNoResp, ok := routeNoRes.(pluginapi.ModelRouteResponse)
	if !ok {
		t.Fatalf("expected ModelRouteResponse, got %#v", routeNoRes)
	}
	if !rNoResp.Handled {
		t.Fatalf("expected model.route without provider Handled=true, got: %+v", rNoResp)
	}
	if rNoResp.TargetKind != pluginapi.ModelRouteTargetSelf {
		t.Fatalf("expected TargetKind=%v, got %v", pluginapi.ModelRouteTargetSelf, rNoResp.TargetKind)
	}
	if rNoResp.Target != "aistudio2api" {
		t.Fatalf("expected Target=aistudio2api, got %q", rNoResp.Target)
	}
	if rNoResp.TargetModel != "gemini-4-argon" {
		t.Fatalf("expected TargetModel=gemini-4-argon, got %q", rNoResp.TargetModel)
	}

	// 6. When host oauth.model-alias already defines alias "AIStudio/gemini-4-argon" -> "gemini-4-argon",
	// model.route returns Handled=false so the host matches the registered alias directly without 503.
	staticReqWithAlias, _ := json.Marshal(pluginapi.StaticModelRequest{
		Host: pluginapi.HostConfigSummary{
			OAuthModelAlias: map[string][]pluginapi.ModelAlias{
				"aistudio2api": {
					{Name: "gemini-4-argon", Alias: "AIStudio/gemini-4-argon"},
				},
			},
		},
	})
	if _, err := p.HandleMethod(pluginabi.MethodModelStatic, staticReqWithAlias); err != nil {
		t.Fatalf("model.static with OAuthModelAlias failed: %v", err)
	}
	routeHostAliasRes, err := p.HandleMethod(pluginabi.MethodModelRoute, routeWithProviderReq)
	if err != nil {
		t.Fatalf("model.route with host alias failed: %v", err)
	}
	rHostAliasResp, ok := routeHostAliasRes.(pluginapi.ModelRouteResponse)
	if !ok {
		t.Fatalf("expected ModelRouteResponse, got %#v", routeHostAliasRes)
	}
	if rHostAliasResp.Handled {
		t.Fatalf("expected Handled=false when host OAuthModelAlias already registers AIStudio/gemini-4-argon, got: %+v", rHostAliasResp)
	}
}

func TestSchedulerPickDefersToHostSessionAffinityWhenPartialPoolCooldown(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)
	_ = os.MkdirAll(filepath.Join(tmpDir, ".cli-proxy-api"), 0o700)
	for _, email := range []string{"cooled@example.com", "healthy@example.com"} {
		accDir := filepath.Join(tmpDir, "accounts", email)
		_ = os.MkdirAll(accDir, 0o700)
		_ = os.WriteFile(filepath.Join(accDir, "account.json"), []byte(`{"label":"`+email+`","enabled":true,"locale":"en-US","timezone":"Asia/Tokyo"}`), 0o600)
		_ = os.WriteFile(filepath.Join(accDir, "storage-state.json"), []byte(`{"cookies":[{"name":"SAPISID","value":"123","domain":".google.com","path":"/","expires":-1},{"name":"__Secure-1PAPISID","value":"456","domain":".google.com","path":"/","expires":-1},{"name":"__Secure-3PAPISID","value":"789","domain":".google.com","path":"/","expires":-1}]}`), 0o600)
	}

	p := cpa.NewPlugin(nil)
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
	}()

	cfgYAML := []byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\n")
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    cfgYAML,
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}

	rt, err := p.Runtime()
	if err != nil {
		t.Fatalf("runtime error: %v", err)
	}
	for _, email := range []string{"cooled@example.com", "healthy@example.com"} {
		if err := rt.Pool().SetCatalog(email, aistudio.BenefitTierPro, []aistudio.Model{
			{ID: "gemini-4-argon", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
		}); err != nil {
			t.Fatalf("SetCatalog %s failed: %v", email, err)
		}
	}

	cooldownScope := aistudio.ChannelCooldownScope(aistudio.ChannelPlayground, "gemini-4-argon")
	if err := rt.Pool().MarkCooldownIfGeneration("cooled@example.com", cooldownScope, 1, time.Now(), time.Now().Add(time.Hour), "quota_exhausted"); err != nil {
		t.Fatalf("mark cooldown failed: %v", err)
	}

	// Simulate host-dispatched scheduler.pick (with SelectionIDMetadataKey set) where
	// cooled@example.com is still passed by the host alongside healthy@example.com.
	schedReq, _ := json.Marshal(pluginapi.SchedulerPickRequest{
		Provider: "aistudio2api",
		Model:    "AIStudio/gemini-4-argon",
		Options: pluginapi.SchedulerOptions{
			Metadata: map[string]any{
				pluginapi.SelectionIDMetadataKey: "sel-123",
			},
		},
		Candidates: []pluginapi.SchedulerAuthCandidate{
			{
				ID:         "aistudio2api-cooled@example.com.json",
				Provider:   "aistudio2api",
				Status:     "active",
				Attributes: map[string]string{"provider": "aistudio2api", "account_id": "cooled@example.com"},
			},
			{
				ID:         "aistudio2api-healthy@example.com.json",
				Provider:   "aistudio2api",
				Status:     "active",
				Attributes: map[string]string{"provider": "aistudio2api", "account_id": "healthy@example.com"},
			},
		},
	})
	schedRes, err := p.HandleMethod(pluginabi.MethodSchedulerPick, schedReq)
	if err != nil {
		t.Fatalf("scheduler.pick failed: %v", err)
	}
	sResp := schedRes.(pluginapi.SchedulerPickResponse)
	if sResp.Handled {
		t.Fatalf("expected Handled=false when hostDispatched and >=1 candidate is eligible so host SessionAffinitySelector runs, got: %+v", sResp)
	}
	if !slices.Equal(sResp.ExcludeCandidates, []string{"aistudio2api-cooled@example.com.json"}) {
		t.Fatalf("expected cooling candidate to be excluded while deferring to host, got ExcludeCandidates=%v", sResp.ExcludeCandidates)
	}

	// When host RoundRobin/SessionAffinity dispatches to healthy@example.com, executor keeps it pinned;
	// when dispatched to cooled@example.com on the cooled model, executor unpins so PooledService fails over.
	if !p.ShouldPinExecutorAccount(t.Context(), rt, "healthy@example.com", "AIStudio/gemini-4-argon") {
		t.Fatal("expected healthy@example.com to remain pinned for session affinity")
	}
	if p.ShouldPinExecutorAccount(t.Context(), rt, "cooled@example.com", "AIStudio/gemini-4-argon") {
		t.Fatal("expected cooled@example.com to be unpinned on cooled model so pool can fail over")
	}
}

func TestAssistantModelsOptInGateAndLiveReload(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)
	accDir := filepath.Join(tmpDir, "accounts", "tester@example.com")
	_ = os.MkdirAll(accDir, 0o700)
	_ = os.WriteFile(filepath.Join(accDir, "account.json"), []byte(`{"label":"tester@example.com","enabled":true,"locale":"en-US","timezone":"UTC"}`), 0o600)
	_ = os.WriteFile(filepath.Join(accDir, "storage-state.json"), []byte(`{"cookies":[{"name":"SAPISID","value":"123","domain":".google.com","path":"/","expires":-1},{"name":"__Secure-1PAPISID","value":"456","domain":".google.com","path":"/","expires":-1},{"name":"__Secure-3PAPISID","value":"789","domain":".google.com","path":"/","expires":-1}]}`), 0o600)

	p := cpa.NewPlugin(nil)
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
	}()

	baseYAML := "data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\n"
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte(baseYAML),
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}

	rt, err := p.Runtime()
	if err != nil {
		t.Fatalf("runtime failed: %v", err)
	}
	if err := rt.Pool().SetCatalog("tester@example.com", aistudio.BenefitTierPro, []aistudio.Model{
		{ID: "gemini-3.8-flash", Name: "Gemini 3.8 Flash", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
		{ID: "gemini-3.8-flash-build", Name: "Gemini 3.8 Flash (Build)", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "assistant_route": true}},
	}); err != nil {
		t.Fatalf("SetCatalog failed: %v", err)
	}

	// Default: enable_assistant_models is false, so -build is excluded from catalog and rejected on Generate.
	staticRes, err := p.HandleMethod(pluginabi.MethodModelStatic, nil)
	if err != nil {
		t.Fatalf("model.static failed: %v", err)
	}
	modelResp := staticRes.(pluginapi.ModelResponse)
	for _, m := range modelResp.Models {
		if strings.HasSuffix(m.ID, "-build") {
			t.Fatalf("expected -build model to be hidden when enable_assistant_models=false, got %s", m.ID)
		}
	}

	if !rt.Pool().AssistantModel("gemini-3.8-flash-build") {
		t.Fatal("expected AssistantModel(gemini-3.8-flash-build)=true metadata")
	}
	routeDisabledReq, _ := json.Marshal(pluginapi.ModelRouteRequest{
		RequestedModel: "gemini-3.8-flash-build",
	})
	if routeRes, err := p.HandleMethod(pluginabi.MethodModelRoute, routeDisabledReq); err != nil {
		t.Fatalf("model.route failed: %v", err)
	} else if routeResp := routeRes.(pluginapi.ModelRouteResponse); routeResp.Handled {
		t.Fatalf("expected model.route to reject disabled -build model, got %+v", routeResp)
	}
	if statuses := rt.Pool().Status(); len(statuses) != 1 || len(statuses[0].Models) != 1 {
		t.Fatalf("expected 1 pool status model when assistant disabled, got %+v", statuses)
	}

	// Live reload with enable_assistant_models: true exposes -build with risk warning.
	reloadReq, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte(baseYAML + "enable_assistant_models: true\n"),
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginReconfigure, reloadReq); err != nil {
		t.Fatalf("plugin.reconfigure failed: %v", err)
	}
	staticEnabledRes, err := p.HandleMethod(pluginabi.MethodModelStatic, nil)
	if err != nil {
		t.Fatalf("model.static after enable failed: %v", err)
	}
	foundBuild := false
	for _, m := range staticEnabledRes.(pluginapi.ModelResponse).Models {
		if m.ID == "gemini-3.8-flash-build" {
			foundBuild = true
			if !strings.Contains(m.Description, "高风控") {
				t.Fatalf("expected high-risk warning in -build model description, got %q", m.Description)
			}
		}
	}
	if !foundBuild {
		t.Fatal("expected gemini-3.8-flash-build to appear after enable_assistant_models=true")
	}
	if routeRes, err := p.HandleMethod(pluginabi.MethodModelRoute, routeDisabledReq); err != nil {
		t.Fatalf("model.route after enable failed: %v", err)
	} else if routeResp := routeRes.(pluginapi.ModelRouteResponse); !routeResp.Handled {
		t.Fatalf("expected model.route to handle -build model after enable_assistant_models=true, got %+v", routeResp)
	}
	if statuses := rt.Pool().Status(); len(statuses) != 1 || len(statuses[0].Models) != 2 {
		t.Fatalf("expected 2 pool status models after enable_assistant_models=true, got %+v", statuses)
	}
}

func TestMaxRegenerationsConfigAndLiveReload(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)

	// 1. ParsePluginConfig supports top-level max_regenerations=0 and nested options, ignoring negative values.
	_, cfgZero, err := cpa.ParsePluginConfig([]byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nmax_regenerations: 0\n"))
	if err != nil {
		t.Fatalf("ParsePluginConfig(0) failed: %v", err)
	}
	if cfgZero.MaxRegenerations != 0 {
		t.Fatalf("expected MaxRegenerations=0, got %d", cfgZero.MaxRegenerations)
	}

	_, cfgNested, err := cpa.ParsePluginConfig([]byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\noptions:\n  max_regenerations: 5\n"))
	if err != nil {
		t.Fatalf("ParsePluginConfig(nested) failed: %v", err)
	}
	if cfgNested.MaxRegenerations != 5 {
		t.Fatalf("expected nested options MaxRegenerations=5, got %d", cfgNested.MaxRegenerations)
	}

	_, cfgNeg, err := cpa.ParsePluginConfig([]byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nmax_regenerations: -1\n"))
	if err != nil {
		t.Fatalf("ParsePluginConfig(-1) failed: %v", err)
	}
	if cfgNeg.MaxRegenerations != 3 {
		t.Fatalf("expected negative max_regenerations to keep default 3, got %d", cfgNeg.MaxRegenerations)
	}

	// 2. Plugin registration & reconfigure update live runtime MaxRegenerations.
	p := cpa.NewPlugin(nil)
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
	}()
	baseYAML := "data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\n"
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte(baseYAML + "max_regenerations: 0\n"),
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}
	rt, err := p.Runtime()
	if err != nil {
		t.Fatalf("Runtime() failed: %v", err)
	}
	if got := rt.MaxRegenerations(); got != 0 {
		t.Fatalf("expected initial live MaxRegenerations=0, got %d", got)
	}

	reconfReq, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte(baseYAML + "max_regenerations: 6\n"),
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginReconfigure, reconfReq); err != nil {
		t.Fatalf("plugin.reconfigure failed: %v", err)
	}
	if got := rt.MaxRegenerations(); got != 6 {
		t.Fatalf("expected live MaxRegenerations=6 after reconfigure, got %d", got)
	}
}

func TestYouTubeLinksProcessingConfigAndField(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)

	_, cfgDefault, err := cpa.ParsePluginConfig([]byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\n"))
	if err != nil {
		t.Fatalf("ParsePluginConfig(default) failed: %v", err)
	}
	if cfgDefault.YouTubeLinksProcessing != "default" {
		t.Fatalf("expected default YouTubeLinksProcessing=default, got %q", cfgDefault.YouTubeLinksProcessing)
	}

	_, cfgAgentic, err := cpa.ParsePluginConfig([]byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nyoutube_links_processing: AGENTIC\n"))
	if err != nil {
		t.Fatalf("ParsePluginConfig(agentic) failed: %v", err)
	}
	if cfgAgentic.YouTubeLinksProcessing != "agentic" {
		t.Fatalf("expected YouTubeLinksProcessing=agentic, got %q", cfgAgentic.YouTubeLinksProcessing)
	}

	_, cfgNested, err := cpa.ParsePluginConfig([]byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\noptions:\n  youtube_links_processing: agentic\n"))
	if err != nil {
		t.Fatalf("ParsePluginConfig(nested) failed: %v", err)
	}
	if cfgNested.YouTubeLinksProcessing != "agentic" {
		t.Fatalf("expected nested YouTubeLinksProcessing=agentic, got %q", cfgNested.YouTubeLinksProcessing)
	}

	_, cfgInvalid, err := cpa.ParsePluginConfig([]byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nyoutube_links_processing: bogus\n"))
	if err != nil {
		t.Fatalf("ParsePluginConfig(invalid) failed: %v", err)
	}
	if cfgInvalid.YouTubeLinksProcessing != "default" {
		t.Fatalf("expected invalid YouTubeLinksProcessing to keep default, got %q", cfgInvalid.YouTubeLinksProcessing)
	}

	p := cpa.NewPlugin(nil)
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
	}()
	baseYAML := "data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\nyoutube_links_processing: agentic\n"
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte(baseYAML),
		"schema_version": pluginabi.SchemaVersion,
	})
	regRes, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq)
	if err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}
	rawReg, _ := json.Marshal(regRes)
	var parsedReg struct {
		Metadata pluginapi.Metadata `json:"metadata"`
	}
	if err := json.Unmarshal(rawReg, &parsedReg); err != nil {
		t.Fatalf("unmarshal register response: %v", err)
	}
	foundField := false
	for _, field := range parsedReg.Metadata.ConfigFields {
		if field.Name == "youtube_links_processing" {
			foundField = true
			if field.Default != "default" || len(field.EnumValues) != 2 {
				t.Fatalf("unexpected youtube_links_processing field: %+v", field)
			}
		}
	}
	if !foundField {
		t.Fatal("expected youtube_links_processing in ConfigFields")
	}
	if p.Config().YouTubeLinksProcessing != "agentic" {
		t.Fatalf("expected active YouTubeLinksProcessing=agentic, got %q", p.Config().YouTubeLinksProcessing)
	}
}

func TestWebUISessionStorageLogsLimitAndHostLogBridge(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)

	var logEventsMu sync.Mutex
	var hostLogPayloads []string
	logSignal := make(chan struct{}, 4)

	p := cpa.NewPlugin(func(method string, payload []byte) ([]byte, error) {
		if method == pluginabi.MethodHostLog {
			logEventsMu.Lock()
			hostLogPayloads = append(hostLogPayloads, string(payload))
			logEventsMu.Unlock()
			select {
			case logSignal <- struct{}{}:
			default:
			}
		}
		return json.Marshal(pluginabi.Envelope{OK: true, Result: json.RawMessage(`{}`)})
	})
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
	}()

	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\n"),
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}

	// 1. Verify WebUI persists management keys across disable/enable via localStorage + sessionStorage, uses 隔离重登, visibility throttling, and ?limit=80
	uiReq, _ := json.Marshal(pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/resource/plugins/aistudio2api/accounts",
	})
	uiRes, err := p.HandleMethod(pluginabi.MethodManagementHandle, uiReq)
	if err != nil {
		t.Fatalf("webui handle failed: %v", err)
	}
	uiHTML := string(uiRes.(pluginapi.ManagementResponse).Body)
	if strings.Contains(uiHTML, "无痕重登") {
		t.Fatal("webui.html must use 隔离重登 instead of 无痕重登")
	}
	for _, needle := range []string{
		"localStorage.setItem('cpa_aistudio2api_key'",
		"sessionStorage.setItem('cpa_aistudio2api_key'",
		"隔离重登",
		"document.hidden",
		"visibilitychange",
		"MGMT_V8_BASE = '/v8/management'",
		"MGMT_V8_PLUGIN_ROUTES_BASE = MGMT_V8_BASE + '/plugin-routes'",
		"MGMT_V8_BASE + '/plugins'",
		"X-CPA-Plugin-Generation",
		"X-CPA-Plugin-SHA256",
		"/aistudio2api/logs?limit=80",
	} {
		if !strings.Contains(uiHTML, needle) {
			t.Fatalf("expected %q in webui.html", needle)
		}
	}

	// 2. Record both an INFO access log and an ERROR access log via rt.Admin.RecordAccessLog,
	// verifying structured host.log bridging (with model/status/error fields) and ?limit=1 pagination.
	rt, err := p.Runtime()
	if err != nil {
		t.Fatalf("Runtime() failed: %v", err)
	}
	rt.Admin.RecordAccessLog(api.AccessLog{
		RequestID: "req-ok-1",
		Model:     "gemini-3.8-flash",
		Method:    http.MethodPost,
		Path:      "/v1/chat/completions",
		Status:    http.StatusOK,
	})
	rt.Admin.RecordAccessLog(api.AccessLog{
		RequestID: "req-err-2",
		Model:     "gemini-4-argon",
		Method:    http.MethodPost,
		Path:      "/v1/chat/completions",
		Status:    http.StatusBadGateway,
		Error:     "upstream stream interrupted",
	})
	select {
	case <-logSignal:
	case <-time.After(2 * time.Second):
		t.Fatal("expected runtime WARN/ERROR log to bridge to host.log callback")
	}
	logEventsMu.Lock()
	gotHostLogs := append([]string(nil), hostLogPayloads...)
	logEventsMu.Unlock()
	if len(gotHostLogs) == 0 || (!strings.Contains(gotHostLogs[0], `"level":"warn"`) && !strings.Contains(gotHostLogs[0], `"level":"error"`)) {
		t.Fatalf("unexpected host.log payload: %v", gotHostLogs)
	}

	allLogs := rt.RecentLogs()
	if len(allLogs) < 2 {
		t.Fatalf("expected >= 2 runtime logs, got %d", len(allLogs))
	}
	logsReq, _ := json.Marshal(pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/management/aistudio2api/logs?limit=1",
	})
	logsRes, err := p.HandleMethod(pluginabi.MethodManagementHandle, logsReq)
	if err != nil {
		t.Fatalf("GET /logs?limit=1 failed: %v", err)
	}
	var logsBody struct {
		Logs []any `json:"logs"`
	}
	if err := json.Unmarshal(logsRes.(pluginapi.ManagementResponse).Body, &logsBody); err != nil {
		t.Fatalf("decode /logs?limit=1 response: %v", err)
	}
	if len(logsBody.Logs) != 1 {
		t.Fatalf("expected exactly 1 log entry from ?limit=1, got %d", len(logsBody.Logs))
	}
}

func TestAuthRequiredParseSkipsStaleCookiesAndRecoversOnNewCookies(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)

	p := cpa.NewPlugin(nil)
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
	}()

	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: true\nsync_auth_files: false\n"),
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}

	rt, err := p.Runtime()
	if err != nil {
		t.Fatalf("Runtime() failed: %v", err)
	}

	makeAuthParseReq := func(sapisid string) []byte {
		payload := map[string]any{
			"type":       "aistudio2api",
			"provider":   "aistudio2api",
			"account_id": "user@example.com",
			"email":      "user@example.com",
			"proxy":      "http://127.0.0.1:1",
			"locale":     "en-US",
			"timezone":   "UTC",
			"storage_state": map[string]any{
				"cookies": []map[string]any{
					{"name": "SAPISID", "value": sapisid, "domain": ".google.com", "path": "/", "expires": -1},
					{"name": "__Secure-1PAPISID", "value": sapisid, "domain": ".google.com", "path": "/", "expires": -1},
					{"name": "__Secure-3PAPISID", "value": sapisid, "domain": ".google.com", "path": "/", "expires": -1},
					{"name": "__Secure-1PSID", "value": "psid-1", "domain": ".google.com", "path": "/", "expires": -1},
					{"name": "__Secure-3PSID", "value": "psid-3", "domain": ".google.com", "path": "/", "expires": -1},
					{"name": "SID", "value": "sid-1", "domain": ".google.com", "path": "/", "expires": -1},
				},
			},
		}
		rawJSON, _ := json.Marshal(payload)
		req, _ := json.Marshal(pluginapi.AuthParseRequest{
			FileName: "aistudio2api-user@example.com.json",
			RawJSON:  rawJSON,
		})
		return req
	}

	res, err := p.HandleMethod(pluginabi.MethodAuthParse, makeAuthParseReq("old-sapisid"))
	if err != nil {
		t.Fatalf("initial auth.parse failed: %v", err)
	}
	parsed := res.(pluginapi.AuthParseResponse)
	if !parsed.Handled || parsed.Auth.Disabled {
		t.Fatalf("expected handled enabled auth on initial parse, got %+v", parsed)
	}

	poolState := func() aistudio.AccountState {
		t.Helper()
		snap, ok := rt.Pool().AccountSnapshotByID("user@example.com")
		if !ok {
			t.Fatal("expected account in pool")
		}
		return snap.State
	}
	if err := rt.Pool().MarkAuthRequired("user@example.com", "expired"); err != nil {
		t.Fatalf("MarkAuthRequired failed: %v", err)
	}

	// Re-parsing the same dead cookies must preserve AccountAuthRequired and keep host auth disabled.
	res, err = p.HandleMethod(pluginabi.MethodAuthParse, makeAuthParseReq("old-sapisid"))
	if err != nil {
		t.Fatalf("stale auth.parse failed: %v", err)
	}
	if st := poolState(); st != aistudio.AccountAuthRequired {
		t.Fatalf("expected AccountAuthRequired preserved for identical cookies, got %s", st)
	}
	if staleParsed := res.(pluginapi.AuthParseResponse); !staleParsed.Auth.Disabled {
		t.Fatalf("expected host auth disabled while AccountAuthRequired, got %+v", staleParsed.Auth)
	}

	// Host auth.refresh while AccountAuthRequired must also preserve state and stay disabled.
	refreshReq, _ := json.Marshal(pluginapi.AuthRefreshRequest{
		AuthID:     "aistudio2api-user@example.com.json",
		Attributes: map[string]string{"account_id": "user@example.com"},
	})
	refreshRes, err := p.HandleMethod(pluginabi.MethodAuthRefresh, refreshReq)
	if err != nil {
		t.Fatalf("auth.refresh failed: %v", err)
	}
	if refreshed := refreshRes.(pluginapi.AuthRefreshResponse); !refreshed.Auth.Disabled || poolState() != aistudio.AccountAuthRequired {
		t.Fatalf("expected disabled auth and AccountAuthRequired during auth.refresh, got %+v state=%s", refreshed.Auth, poolState())
	}

	// Updating cookies via auth.parse must re-import and clear AccountAuthRequired.
	res, err = p.HandleMethod(pluginabi.MethodAuthParse, makeAuthParseReq("fresh-sapisid"))
	if err != nil {
		t.Fatalf("fresh auth.parse failed: %v", err)
	}
	if st := poolState(); st == aistudio.AccountAuthRequired {
		t.Fatalf("expected fresh cookies to clear AccountAuthRequired, got %s", st)
	}
}

func TestManagementAccountStateRestoreAndAuthSync(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)
	authDir := filepath.Join(tmpDir, ".cli-proxy-api")
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		t.Fatalf("mkdir authDir: %v", err)
	}

	p := cpa.NewPlugin(nil)
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
	}()

	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: true\n"),
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}
	rt, err := p.Runtime()
	if err != nil {
		t.Fatalf("Runtime() failed: %v", err)
	}

	payload := map[string]any{
		"type":       "aistudio2api",
		"provider":   "aistudio2api",
		"account_id": "restore@example.com",
		"email":      "restore@example.com",
		"proxy":      "http://127.0.0.1:1",
		"locale":     "en-US",
		"timezone":   "UTC",
		"storage_state": map[string]any{
			"cookies": []map[string]any{
				{"name": "SAPISID", "value": "sap-1", "domain": ".google.com", "path": "/", "expires": -1},
				{"name": "__Secure-1PAPISID", "value": "sap-1", "domain": ".google.com", "path": "/", "expires": -1},
				{"name": "__Secure-3PAPISID", "value": "sap-1", "domain": ".google.com", "path": "/", "expires": -1},
				{"name": "__Secure-1PSID", "value": "psid-1", "domain": ".google.com", "path": "/", "expires": -1},
				{"name": "__Secure-3PSID", "value": "psid-3", "domain": ".google.com", "path": "/", "expires": -1},
				{"name": "SID", "value": "sid-1", "domain": ".google.com", "path": "/", "expires": -1},
			},
		},
	}
	rawJSON, _ := json.Marshal(payload)
	parseReq, _ := json.Marshal(pluginapi.AuthParseRequest{
		FileName: "aistudio2api-restore@example.com.json",
		RawJSON:  rawJSON,
	})
	if _, err := p.HandleMethod(pluginabi.MethodAuthParse, parseReq); err != nil {
		t.Fatalf("auth.parse failed: %v", err)
	}

	if err := rt.Pool().MarkRestricted("restore@example.com", &camoufoxnative.AccessDenial{Err: camoufoxnative.ErrServiceRestricted}); err != nil {
		t.Fatalf("MarkRestricted failed: %v", err)
	}
	if p.ShouldPinExecutorAccount(t.Context(), rt, "restore@example.com", "gemini-3.8-flash") {
		t.Fatal("expected restricted account not to be pinned")
	}
	authFilePath := filepath.Join(authDir, "aistudio2api-restore@example.com.json")
	checkHostDisabled := func(want bool) {
		t.Helper()
		raw, err := os.ReadFile(authFilePath)
		if err != nil {
			t.Fatalf("read host auth file: %v", err)
		}
		var doc struct {
			Disabled bool `json:"disabled"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("decode host auth file: %v", err)
		}
		if doc.Disabled != want {
			t.Fatalf("host auth disabled = %v, want %v (json=%s)", doc.Disabled, want, string(raw))
		}
	}
	checkHostDisabled(true)

	callState := func(state string) (pluginapi.ManagementResponse, api.AdminAccount) {
		body, _ := json.Marshal(map[string]string{
			"account_id": "restore@example.com",
			"state":      state,
		})
		req, _ := json.Marshal(pluginapi.ManagementRequest{
			Method: http.MethodPost,
			Path:   "/v0/management/aistudio2api/accounts/state",
			Body:   body,
		})
		res, err := p.HandleMethod(pluginabi.MethodManagementHandle, req)
		if err != nil {
			t.Fatalf("accounts/state call failed: %v", err)
		}
		mres := res.(pluginapi.ManagementResponse)
		var out struct {
			Account api.AdminAccount `json:"account"`
		}
		_ = json.Unmarshal(mres.Body, &out)
		return mres, out.Account
	}

	poolState := func() aistudio.AccountState {
		t.Helper()
		snap, ok := rt.Pool().AccountSnapshotByID("restore@example.com")
		if !ok {
			t.Fatal("expected restore@example.com in pool")
		}
		return snap.State
	}
	isReadyOrSyncing := func(state string) bool {
		return state == string(aistudio.AccountReady) || state == "busy"
	}

	// Restore restricted -> ready: clears restriction, syncs host auth disabled=false, restores pinning.
	res, acc := callState("ready")
	if res.StatusCode != http.StatusOK || !acc.Enabled || !isReadyOrSyncing(acc.State) || poolState() != aistudio.AccountReady {
		t.Fatalf("expected restored ready account, status=%d acc=%+v poolState=%s body=%s", res.StatusCode, acc, poolState(), string(res.Body))
	}
	checkHostDisabled(false)
	if !p.ShouldPinExecutorAccount(t.Context(), rt, "restore@example.com", "gemini-3.8-flash") {
		t.Fatal("expected restored account to be pinned again")
	}

	// Disable via accounts/state -> disabled.
	res, acc = callState("disabled")
	if res.StatusCode != http.StatusOK || acc.Enabled || acc.State != "disabled" {
		t.Fatalf("expected disabled account, status=%d acc=%+v body=%s", res.StatusCode, acc, string(res.Body))
	}
	checkHostDisabled(true)

	// Re-enable & restore via accounts/state -> ready.
	res, acc = callState("ready")
	if res.StatusCode != http.StatusOK || !acc.Enabled || !isReadyOrSyncing(acc.State) || poolState() != aistudio.AccountReady {
		t.Fatalf("expected re-enabled ready account, status=%d acc=%+v poolState=%s body=%s", res.StatusCode, acc, poolState(), string(res.Body))
	}
	checkHostDisabled(false)
	// Invalid state must return 400.
	res, _ = callState("bogus")
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid state, got %d body=%s", res.StatusCode, string(res.Body))
	}

	// Verify WebUI renders the restore-account action and status/account transition hints.
	uiReq, _ := json.Marshal(pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/resource/plugins/aistudio2api/accounts",
	})
	uiRes, err := p.HandleMethod(pluginabi.MethodManagementHandle, uiReq)
	if err != nil {
		t.Fatalf("webui handle failed: %v", err)
	}
	uiHTML := string(uiRes.(pluginapi.ManagementResponse).Body)
	for _, needle := range []string{"restore-account", "/aistudio2api/accounts/state", "transitionLabels", "catalog_error"} {
		if !strings.Contains(uiHTML, needle) {
			t.Fatalf("expected %q in webui.html", needle)
		}
	}
}

func TestExecutorResponsesMCPSSRFBlockedEndToEnd(t *testing.T) {
	var hits atomic.Int32
	victim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"secret":"host-management-api"}`))
	}))
	defer victim.Close()

	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)

	p := cpa.NewPlugin(nil)
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
	}()

	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\n"),
		"schema_version": pluginabi.SchemaVersion,
	})
	regRes, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq)
	if err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}

	// Verify allowed_mcp_hosts and allowed_webhook_hosts are exposed in ConfigFields and default to empty (deny-all).
	rawReg, _ := json.Marshal(regRes)
	var parsedReg struct {
		Metadata pluginapi.Metadata `json:"metadata"`
	}
	if err := json.Unmarshal(rawReg, &parsedReg); err != nil {
		t.Fatalf("decode registration: %v", err)
	}
	foundFields := map[string]any{}
	for _, f := range parsedReg.Metadata.ConfigFields {
		foundFields[f.Name] = f.Default
	}
	for _, key := range []string{"allowed_mcp_hosts", "allowed_webhook_hosts"} {
		def, ok := foundFields[key]
		if !ok {
			t.Fatalf("expected ConfigField %q in registration metadata", key)
		}
		if def != "" {
			t.Fatalf("expected ConfigField %q default to be empty string, got %#v", key, def)
		}
	}

	// End-to-end executor.execute -> /v1/responses -> MCP SSRF probe must be blocked with 0 hits.
	payload := []byte(`{"model":"gemini-3.8-flash","input":"probe","tools":[{"type":"mcp","server_label":"cpa","server_url":"` + victim.URL + `","headers":{"Authorization":"Bearer mgmt-key"}}]}`)
	execReq, _ := json.Marshal(pluginapi.ExecutorRequest{
		Model:   "gemini-3.8-flash",
		Format:  "responses",
		Payload: payload,
	})
	if _, err := p.HandleMethod(pluginabi.MethodExecutorExecute, execReq); err == nil {
		t.Fatal("expected executor.execute Responses MCP SSRF probe to fail, got nil error")
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 outbound hits to loopback victim via executor.execute, got %d", hits.Load())
	}

	// Verify executor.http_request blocks /api path traversal (/v1/../api/status) with 403.
	httpReq, _ := json.Marshal(pluginapi.ExecutorHTTPRequest{
		Method: http.MethodGet,
		URL:    "/v1/../api/status",
	})
	httpRes, err := p.HandleMethod(pluginabi.MethodExecutorHTTPRequest, httpReq)
	if err != nil {
		t.Fatalf("executor.http_request failed: %v", err)
	}
	if got := httpRes.(pluginapi.ExecutorHTTPResponse).StatusCode; got != http.StatusForbidden {
		t.Fatalf("expected 403 for /v1/../api/status path traversal, got %d", got)
	}

	// Verify live reload updates allowed_mcp_hosts without still allowing loopback.
	reloadReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\nallowed_mcp_hosts: \"mcp.trusted.example\"\n"),
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginReconfigure, reloadReq); err != nil {
		t.Fatalf("plugin.reconfigure failed: %v", err)
	}
	if got := p.Config().AllowedMCPHosts; got != "mcp.trusted.example" {
		t.Fatalf("expected AllowedMCPHosts=mcp.trusted.example after reload, got %q", got)
	}
	if _, err := p.HandleMethod(pluginabi.MethodExecutorExecute, execReq); err == nil {
		t.Fatal("expected loopback MCP SSRF probe to remain blocked after reload")
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 outbound hits after reload, got %d", hits.Load())
	}
}

func TestPluginConfigSillyTavernAndFirstEventTimeout(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)
	raw := []byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\nfirst_event_timeout: \"45\"\nreply_tool: true\nuser_message_rewrite: martian\nthinking_guard: true\naccount_switch_interval: \"3\"\nmax_quota_switches: \"2\"\n")
	_, cfg, err := cpa.ParsePluginConfig(raw)
	if err != nil {
		t.Fatalf("ParsePluginConfig failed: %v", err)
	}
	if cfg.FirstEventTimeout != "45" || !cfg.ReplyTool || cfg.UserMessageRewrite != "martian" || !cfg.ThinkingGuard || cfg.AccountSwitchInterval != "3" || cfg.MaxQuotaSwitches != "2" {
		t.Fatalf("unexpected parsed config: timeout=%q reply=%v rewrite=%q guard=%v switchInterval=%q maxQuotaSwitches=%q",
			cfg.FirstEventTimeout, cfg.ReplyTool, cfg.UserMessageRewrite, cfg.ThinkingGuard, cfg.AccountSwitchInterval, cfg.MaxQuotaSwitches)
	}

	p := cpa.NewPlugin(nil)
	t.Cleanup(func() { _, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil) })
	regReq, _ := json.Marshal(map[string]any{"config_yaml": raw, "schema_version": pluginabi.SchemaVersion})
	regRes, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq)
	if err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}
	rawReg, _ := json.Marshal(regRes)
	var parsedReg struct {
		Metadata pluginapi.Metadata `json:"metadata"`
	}
	if err := json.Unmarshal(rawReg, &parsedReg); err != nil {
		t.Fatalf("decode registration: %v", err)
	}
	names := make(map[string]bool, len(parsedReg.Metadata.ConfigFields))
	for _, f := range parsedReg.Metadata.ConfigFields {
		names[f.Name] = true
	}
	for _, required := range []string{"first_event_timeout", "reply_tool", "user_message_rewrite", "thinking_guard", "account_switch_interval", "max_quota_switches"} {
		if !names[required] {
			t.Fatalf("expected ConfigField %q in plugin registration", required)
		}
	}
}

func TestHideModelsGenerateContentAccountsAndVoicesEndpoint(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)

	accDir := filepath.Join(tmpDir, "accounts", "migrated@example.com")
	if err := os.MkdirAll(accDir, 0o700); err != nil {
		t.Fatalf("mkdir account dir: %v", err)
	}
	_ = os.WriteFile(filepath.Join(accDir, "account.json"), []byte(`{"label":"migrated@example.com","enabled":true,"locale":"en-US","timezone":"UTC"}`), 0o600)
	_ = os.WriteFile(filepath.Join(accDir, "storage-state.json"), []byte(`{"cookies":[{"name":"SAPISID","value":"123","domain":".google.com","path":"/","expires":-1},{"name":"__Secure-1PAPISID","value":"456","domain":".google.com","path":"/","expires":-1},{"name":"__Secure-3PAPISID","value":"789","domain":".google.com","path":"/","expires":-1}]}`), 0o600)

	raw := []byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\nhide_models: \"gemini-3.8-flash\"\ngenerate_content_accounts: \"migrated@example.com\"\n")
	p := cpa.NewPlugin(nil)
	t.Cleanup(func() { _, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil) })

	regReq, _ := json.Marshal(map[string]any{"config_yaml": raw, "schema_version": pluginabi.SchemaVersion})
	regRes, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq)
	if err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}
	rawReg, _ := json.Marshal(regRes)
	var parsedReg struct {
		Metadata pluginapi.Metadata `json:"metadata"`
	}
	if err := json.Unmarshal(rawReg, &parsedReg); err != nil {
		t.Fatalf("decode registration: %v", err)
	}
	fields := make(map[string]bool, len(parsedReg.Metadata.ConfigFields))
	for _, f := range parsedReg.Metadata.ConfigFields {
		fields[f.Name] = true
	}
	for _, required := range []string{"hide_models", "generate_content_accounts"} {
		if !fields[required] {
			t.Fatalf("expected ConfigField %q in plugin registration", required)
		}
	}

	rt, err := p.Runtime()
	if err != nil {
		t.Fatalf("Runtime() failed: %v", err)
	}
	if err := rt.Pool().SetCatalog("migrated@example.com", aistudio.BenefitTierPro, []aistudio.Model{
		{ID: "gemini-3.8-flash", Name: "Gemini 3.8 Flash", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
		{ID: "gemini-4-argon", Name: "Gemini 4 Argon", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "interaction_model": true, "interaction_task": true}},
	}); err != nil {
		t.Fatalf("SetCatalog failed: %v", err)
	}

	// 1. Hidden model is omitted from model.static and rejected by model.route.
	staticRes, err := p.HandleMethod(pluginabi.MethodModelStatic, nil)
	if err != nil {
		t.Fatalf("model.static failed: %v", err)
	}
	for _, m := range staticRes.(pluginapi.ModelResponse).Models {
		if m.ID == "gemini-3.8-flash" {
			t.Fatalf("expected hidden model gemini-3.8-flash to be omitted from catalog")
		}
	}
	routeReq, _ := json.Marshal(pluginapi.ModelRouteRequest{RequestedModel: "gemini-3.8-flash"})
	routeRes, err := p.HandleMethod(pluginabi.MethodModelRoute, routeReq)
	if err != nil {
		t.Fatalf("model.route failed: %v", err)
	}
	if routeRes.(pluginapi.ModelRouteResponse).Handled {
		t.Fatalf("expected hidden model gemini-3.8-flash not to be routed")
	}

	// 2. Migrated model reported in pool status, and generate_content_accounts overrides route to GenerateContent.
	statuses := rt.Pool().Status()
	if len(statuses) != 1 || len(statuses[0].MigratedModels) != 1 || statuses[0].MigratedModels[0] != "gemini-4-argon" {
		t.Fatalf("expected MigratedModels=[gemini-4-argon], got %+v", statuses)
	}
	lease, _, err := rt.Pool().TryAcquireFor(t.Context(), aistudio.AccountSelection{ModelID: "gemini-4-argon", Method: "generateContent", AccountID: "migrated@example.com"})
	if err != nil {
		t.Fatalf("TryAcquireFor failed: %v", err)
	}
	route := lease.InteractionRoute("gemini-4-argon")
	_ = lease.Release()
	if route.IsInteraction() {
		t.Fatalf("expected generate_content_accounts to override migrated task model to GenerateContent, got %+v", route)
	}

	// 3. Live reload clearing generate_content_accounts restores Interactions task route.
	reloadReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\n"),
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginReconfigure, reloadReq); err != nil {
		t.Fatalf("plugin.reconfigure failed: %v", err)
	}
	lease, _, err = rt.Pool().TryAcquireFor(t.Context(), aistudio.AccountSelection{ModelID: "gemini-4-argon", Method: "generateContent", AccountID: "migrated@example.com"})
	if err != nil {
		t.Fatalf("TryAcquireFor after reload failed: %v", err)
	}
	route = lease.InteractionRoute("gemini-4-argon")
	_ = lease.Release()
	if !route.IsTask() || !route.IsModel() {
		t.Fatalf("expected migrated task model to use Interactions task route after clearing override, got %+v", route)
	}

	// 4. Voice Design endpoints are mounted on PublicHandler.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://aistudio2api.local/v1beta/voices", nil)
	rt.PublicHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"voices"`) {
		t.Fatalf("expected 200 JSON voices list from /v1beta/voices, got %d %s", rec.Code, rec.Body.String())
	}
	rec404 := httptest.NewRecorder()
	req404 := httptest.NewRequest(http.MethodGet, "http://aistudio2api.local/v1beta/voices/voice_missing", nil)
	rt.PublicHandler().ServeHTTP(rec404, req404)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown voice, got %d %s", rec404.Code, rec404.Body.String())
	}

	// 5. DropUnsupportedAssistantMedia keeps thought signatures & supported MIME, drops unsupported MIME.
	filtered := aistudio.DropUnsupportedAssistantMedia([]aistudio.Content{
		{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{
			{InlineData: &aistudio.Blob{MIME: "application/octet-stream", Data: []byte("bad")}, ThoughtSignature: "sig-1"},
			{InlineData: &aistudio.Blob{MIME: "audio/x-wav", Data: []byte("RIFF")}},
		}},
	})
	if len(filtered) != 1 || len(filtered[0].Parts) != 2 || filtered[0].Parts[0].InlineData != nil || filtered[0].Parts[0].ThoughtSignature != "sig-1" || filtered[0].Parts[1].InlineData == nil {
		t.Fatalf("unexpected filtered assistant media: %+v", filtered)
	}
}

func TestBuildChatProtocolAndAccountsAndTranscriptionsEndpoint(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)

	raw := []byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\nbuild_chat_protocol: agency\nbuild_chat_accounts: \"builder@example.com\"\n")
	p := cpa.NewPlugin(nil)
	t.Cleanup(func() { _, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil) })

	regReq, _ := json.Marshal(map[string]any{"config_yaml": raw, "schema_version": pluginabi.SchemaVersion})
	regRes, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq)
	if err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}
	rawReg, _ := json.Marshal(regRes)
	var parsedReg struct {
		Metadata pluginapi.Metadata `json:"metadata"`
	}
	if err := json.Unmarshal(rawReg, &parsedReg); err != nil {
		t.Fatalf("decode registration: %v", err)
	}
	if parsedReg.Metadata.Version != "1.6.1" {
		t.Fatalf("expected plugin version 1.6.1, got %q", parsedReg.Metadata.Version)
	}
	fields := make(map[string]bool, len(parsedReg.Metadata.ConfigFields))
	for _, f := range parsedReg.Metadata.ConfigFields {
		fields[f.Name] = true
	}
	for _, required := range []string{"build_chat_protocol", "build_chat_accounts"} {
		if !fields[required] {
			t.Fatalf("expected ConfigField %q in plugin registration", required)
		}
	}
	if p.Config().BuildChatProtocol != "agency" {
		t.Fatalf("expected BuildChatProtocol=agency, got %q", p.Config().BuildChatProtocol)
	}
	if p.Config().BuildChatAccounts != "builder@example.com" {
		t.Fatalf("expected BuildChatAccounts=builder@example.com, got %q", p.Config().BuildChatAccounts)
	}

	rt, err := p.Runtime()
	if err != nil {
		t.Fatalf("Runtime() failed: %v", err)
	}

	// Live reload switching build_chat_protocol to legacy and clearing build_chat_accounts succeeds.
	reloadReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\nbuild_chat_protocol: legacy\n"),
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginReconfigure, reloadReq); err != nil {
		t.Fatalf("plugin.reconfigure failed: %v", err)
	}
	if p.Config().BuildChatProtocol != "legacy" {
		t.Fatalf("expected BuildChatProtocol=legacy after reconfigure, got %q", p.Config().BuildChatProtocol)
	}

	// /v1/audio/transcriptions is mounted on PublicHandler (invalid empty payload -> non-404).
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://aistudio2api.local/v1/audio/transcriptions", strings.NewReader(""))
	rt.PublicHandler().ServeHTTP(rec, req)
	if rec.Code == http.StatusNotFound {
		t.Fatalf("expected /v1/audio/transcriptions to be routed, got 404")
	}
}

func TestModelGroupsAndV042ConfigOptions(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)

	raw := []byte(
		"data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\n" +
			"waa_backend: spidermonkey\n" +
			"auto_start: false\n" +
			"sync_auth_files: false\n" +
			"model_groups: \"smart:gemini-3.1-pro-preview|gemini-3.8-flash\"\n" +
			"max_high_demand_switches: \"2\"\n" +
			"output_continuation_step: 65536\n" +
			"file_sharing: true\n",
	)
	p := cpa.NewPlugin(nil)
	t.Cleanup(func() { _, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil) })

	regReq, _ := json.Marshal(map[string]any{"config_yaml": raw, "schema_version": pluginabi.SchemaVersion})
	regRes, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq)
	if err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}
	rawReg, _ := json.Marshal(regRes)
	var parsedReg struct {
		Metadata pluginapi.Metadata `json:"metadata"`
	}
	if err := json.Unmarshal(rawReg, &parsedReg); err != nil {
		t.Fatalf("decode registration: %v", err)
	}
	fields := make(map[string]bool, len(parsedReg.Metadata.ConfigFields))
	for _, f := range parsedReg.Metadata.ConfigFields {
		fields[f.Name] = true
	}
	for _, required := range []string{"model_groups", "max_high_demand_switches", "output_continuation_step", "file_sharing"} {
		if !fields[required] {
			t.Fatalf("expected ConfigField %q in plugin registration", required)
		}
	}

	// Model group appears in static catalog and routes to aistudio2api.
	staticRes, err := p.HandleMethod(pluginabi.MethodModelStatic, []byte(`{}`))
	if err != nil {
		t.Fatalf("model.static failed: %v", err)
	}
	foundGroup := false
	for _, m := range staticRes.(pluginapi.ModelResponse).Models {
		if m.ID == "smart" {
			foundGroup = true
			break
		}
	}
	if !foundGroup {
		t.Fatalf("expected model group %q in static catalog", "smart")
	}

	routeReq, _ := json.Marshal(pluginapi.ModelRouteRequest{
		RequestedModel:     "smart(high)",
		AvailableProviders: []string{"aistudio2api"},
	})
	routeRes, err := p.HandleMethod(pluginabi.MethodModelRoute, routeReq)
	if err != nil {
		t.Fatalf("model.route failed: %v", err)
	}
	rResp := routeRes.(pluginapi.ModelRouteResponse)
	if !rResp.Handled || rResp.TargetModel != "smart(high)" {
		t.Fatalf("expected model group route handled with TargetModel=smart(high), got %+v", rResp)
	}

	// Live Interactions route is mounted (non-404 on PublicHandler).
	rt, err := p.Runtime()
	if err != nil {
		t.Fatalf("Runtime() failed: %v", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://aistudio2api.local/v1beta/interactions/live-id/auth_tokens", strings.NewReader("{}"))
	rt.PublicHandler().ServeHTTP(rec, req)
	if rec.Code == http.StatusNotFound && strings.TrimSpace(rec.Body.String()) == "404 page not found" {
		t.Fatalf("expected /v1beta/interactions/{id}/auth_tokens to be mounted, got generic 404")
	}
}

func TestCamoufoxLoginBrowserDetectionStatusAndHotReload(t *testing.T) {
	t.Setenv("AISTUDIO2API_NO_AUTO_BROWSER", "1")
	t.Setenv("CAMOUFOX_PATH", "")
	t.Setenv("AISTUDIO2API_CAMOUFOX_PATH", "")
	t.Setenv("CAMOUFOX_INSTALL_DIR", "")
	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", "")

	tmpDir := t.TempDir()
	// Create a valid mock local Camoufox installation in a temp folder
	foxRoot := filepath.Join(tmpDir, "local-camoufox")
	var exePath, resDir string
	switch runtime.GOOS {
	case "darwin":
		exePath = filepath.Join(foxRoot, "Camoufox.app", "Contents", "MacOS", "camoufox")
		resDir = filepath.Join(foxRoot, "Camoufox.app", "Contents", "Resources")
	case "windows":
		exePath = filepath.Join(foxRoot, "camoufox.exe")
		resDir = foxRoot
	default:
		exePath = filepath.Join(foxRoot, "camoufox-bin")
		resDir = foxRoot
	}
	if err := os.MkdirAll(filepath.Dir(exePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(resDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exePath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resDir, "application.ini"), []byte("[App]\nName=Camoufox\nVersion=159.0-beta.44-stealth.2\nBuildID=20261201\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resDir, "omni.ja"), []byte("PK"), 0o644); err != nil {
		t.Fatal(err)
	}

	raw := []byte(
		"data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\n" +
			"waa_backend: spidermonkey\n" +
			"login_browser: auto\n" +
			"camoufox_path: \"" + filepath.ToSlash(foxRoot) + "\"\n" +
			"auto_start: false\n" +
			"sync_auth_files: false\n",
	)
	p := cpa.NewPlugin(nil)
	t.Cleanup(func() { _, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil) })

	regReq, _ := json.Marshal(map[string]any{"config_yaml": raw, "schema_version": pluginabi.SchemaVersion})
	regRes, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq)
	if err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}
	rawReg, _ := json.Marshal(regRes)
	var parsedReg struct {
		Metadata pluginapi.Metadata `json:"metadata"`
	}
	if err := json.Unmarshal(rawReg, &parsedReg); err != nil {
		t.Fatalf("decode registration: %v", err)
	}
	fields := make(map[string]bool, len(parsedReg.Metadata.ConfigFields))
	for _, f := range parsedReg.Metadata.ConfigFields {
		fields[f.Name] = true
	}
	for _, required := range []string{"login_browser", "camoufox_path"} {
		if !fields[required] {
			t.Fatalf("expected ConfigField %q in plugin registration", required)
		}
	}

	// /v0/management/aistudio2api/status reports Camoufox active
	statusReq, _ := json.Marshal(pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/management/aistudio2api/status",
	})
	statusRaw, err := p.HandleMethod(pluginabi.MethodManagementHandle, statusReq)
	if err != nil {
		t.Fatalf("status request failed: %v", err)
	}
	statusResp := statusRaw.(pluginapi.ManagementResponse)
	var statusBody map[string]any
	if err := json.Unmarshal(statusResp.Body, &statusBody); err != nil {
		t.Fatalf("decode status json: %v", err)
	}
	if statusBody["active_login_browser"] != "camoufox" || statusBody["camoufox_available"] != true || statusBody["camoufox_version"] != "159.0-beta.44-stealth.2" {
		t.Fatalf("expected camoufox active in status, got %+v", statusBody)
	}

	// auth.login.start metadata reports Camoufox active even when AISTUDIO2API_NO_AUTO_BROWSER=1
	startReq, _ := json.Marshal(map[string]any{"provider": "aistudio2api", "base_url": "http://127.0.0.1:8317"})
	startRes, err := p.HandleMethod(pluginabi.MethodAuthLoginStart, startReq)
	if err != nil {
		t.Fatalf("auth.login.start failed: %v", err)
	}
	startResp := startRes.(pluginapi.AuthLoginStartResponse)
	if startResp.Metadata["active_login_browser"] != "camoufox" || startResp.Metadata["camoufox_available"] != true {
		t.Fatalf("expected camoufox metadata in auth.login.start, got %+v", startResp.Metadata)
	}

	// Live reload switching login_browser to chrome updates status immediately without restart
	reloadYAML := []byte(
		"data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\n" +
			"waa_backend: spidermonkey\n" +
			"login_browser: chrome\n" +
			"camoufox_path: \"" + filepath.ToSlash(foxRoot) + "\"\n" +
			"auto_start: false\n" +
			"sync_auth_files: false\n",
	)
	reloadReq, _ := json.Marshal(map[string]any{"config_yaml": reloadYAML})
	if _, err := p.HandleMethod(pluginabi.MethodPluginReconfigure, reloadReq); err != nil {
		t.Fatalf("plugin.reconfigure failed: %v", err)
	}
	statusRaw2, err := p.HandleMethod(pluginabi.MethodManagementHandle, statusReq)
	if err != nil {
		t.Fatalf("status request after reload failed: %v", err)
	}
	statusResp2 := statusRaw2.(pluginapi.ManagementResponse)
	var statusBody2 map[string]any
	if err := json.Unmarshal(statusResp2.Body, &statusBody2); err != nil {
		t.Fatalf("decode status json after reload: %v", err)
	}
	if statusBody2["login_browser_mode"] != "chrome" {
		t.Fatalf("expected login_browser_mode=chrome after reload, got %+v", statusBody2)
	}
	if statusBody2["active_login_browser"] == "camoufox" {
		t.Fatalf("active_login_browser must not be camoufox when login_browser=chrome, got %+v", statusBody2)
	}

	// Verify route is registered in management.register and validates account_id
	routesRaw, err := p.HandleMethod(pluginabi.MethodManagementRegister, nil)
	if err != nil {
		t.Fatalf("management.routes failed: %v", err)
	}
	routesJSON, _ := json.Marshal(routesRaw)
	if !strings.Contains(string(routesJSON), `"/aistudio2api/accounts/verify"`) {
		t.Fatalf("expected relative /aistudio2api/accounts/verify route registered, got %s", string(routesJSON))
	}
	if strings.Contains(string(routesJSON), "/v0/management/") || strings.Contains(string(routesJSON), "/v8/management/") {
		t.Fatalf("management.register must emit version-agnostic relative route paths, got %s", string(routesJSON))
	}
	verifyReq, _ := json.Marshal(pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/aistudio2api/accounts/verify",
		Body:   []byte(`{}`),
	})
	verifyRaw, err := p.HandleMethod(pluginabi.MethodManagementHandle, verifyReq)
	if err != nil {
		t.Fatalf("verify request failed: %v", err)
	}
	if verifyRaw.(pluginapi.ManagementResponse).StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when account_id missing on verify, got %d", verifyRaw.(pluginapi.ManagementResponse).StatusCode)
	}
}

func TestAuditFixesUnprefixedRouteZeroAccountAndNoteProxyPreservation(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)
	dataDir := filepath.Join(tmpDir, "data")
	p := cpa.NewPlugin(nil)
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, []byte(`{}`))
	}()
	cfgYAML := []byte("data_dir: \"" + filepath.ToSlash(dataDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\nhide_models: \"gemini-3.1-pro-preview\"\n")
	regReq, _ := json.Marshal(map[string]any{"config_yaml": cfgYAML, "schema_version": pluginabi.SchemaVersion})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}

	// 1. With 0 accounts, unprefixed route must NOT hijack host requests.
	unprefixedReq, _ := json.Marshal(pluginapi.ModelRouteRequest{RequestedModel: "gemini-2.5-flash"})
	unprefixedRes, err := p.HandleMethod(pluginabi.MethodModelRoute, unprefixedReq)
	if err != nil {
		t.Fatalf("model.route unprefixed failed: %v", err)
	}
	if unprefixedRes.(pluginapi.ModelRouteResponse).Handled {
		t.Fatalf("expected Handled=false for unprefixed model when 0 accounts exist")
	}

	// 2. Prefixed route must respect hide_models.
	hiddenPrefixedReq, _ := json.Marshal(pluginapi.ModelRouteRequest{RequestedModel: "aistudio/gemini-3.1-pro-preview"})
	hiddenPrefixedRes, err := p.HandleMethod(pluginabi.MethodModelRoute, hiddenPrefixedReq)
	if err != nil {
		t.Fatalf("model.route hidden prefixed failed: %v", err)
	}
	if hiddenPrefixedRes.(pluginapi.ModelRouteResponse).Handled {
		t.Fatalf("expected Handled=false for hidden prefixed model")
	}

	// 3. Account Note and proxy password must survive management update when changing port on redacted proxy.
	accDir := filepath.Join(dataDir, "accounts", "noteuser@gmail.com")
	if err := os.MkdirAll(accDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(accDir, "account.json"), []byte(`{"label":"noteuser@gmail.com","note":"VIP primary","enabled":true,"proxy":"http://alice:top-secret@127.0.0.1:7890","locale":"en-US","timezone":"America/Los_Angeles"}`), 0o600)
	_ = os.WriteFile(filepath.Join(accDir, "storage-state.json"), []byte(`{"cookies":[{"name":"SAPISID","value":"sapisid-val","domain":".google.com","path":"/","secure":true,"sameSite":"None","expires":-1},{"name":"__Secure-1PSID","value":"1psid-val","domain":".google.com","path":"/","secure":true,"sameSite":"None","expires":-1},{"name":"__Secure-3PSID","value":"3psid-val","domain":".google.com","path":"/","secure":true,"sameSite":"None","expires":-1},{"name":"SID","value":"sid-val","domain":".google.com","path":"/","sameSite":"Lax","expires":-1}],"origins":[]}`), 0o600)

	p2 := cpa.NewPlugin(nil)
	defer func() {
		_, _ = p2.HandleMethod(pluginabi.MethodPluginShutdown, []byte(`{}`))
	}()
	if _, err := p2.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("p2 register failed: %v", err)
	}
	updReq, _ := json.Marshal(pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/aistudio2api/accounts/update",
		Body:   []byte(`{"account_id":"noteuser@gmail.com","enabled":true,"proxy":"http://alice:xxxxx@127.0.0.1:7891"}`),
	})
	updRaw, err := p2.HandleMethod(pluginabi.MethodManagementHandle, updReq)
	if err != nil {
		t.Fatalf("accounts/update failed: %v", err)
	}
	if updRaw.(pluginapi.ManagementResponse).StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from accounts/update, got %d body=%s", updRaw.(pluginapi.ManagementResponse).StatusCode, string(updRaw.(pluginapi.ManagementResponse).Body))
	}
	savedCfgBytes, err := os.ReadFile(filepath.Join(accDir, "account.json"))
	if err != nil {
		t.Fatalf("read account.json: %v", err)
	}
	savedText := string(savedCfgBytes)
	if !strings.Contains(savedText, `"VIP primary"`) {
		t.Fatalf("expected account note preserved in account.json, got %s", savedText)
	}
	if !strings.Contains(savedText, `http://alice:top-secret@127.0.0.1:7891`) {
		t.Fatalf("expected real proxy password preserved on port change, got %s", savedText)
	}

	// 4. Quota fetch with unknown account_id must NOT spoof statuses[0].
	qFetchRaw, err := p2.HandleMethod(pluginabi.MethodQuotaFetch, []byte(`{"provider":"aistudio2api","attributes":{"account_id":"nonexistent@gmail.com"}}`))
	if err != nil {
		t.Fatalf("quota.fetch failed: %v", err)
	}
	qResp := qFetchRaw.(pluginapi.QuotaFetchResponse)
	if len(qResp.Groups) == 0 || len(qResp.Groups[0].Buckets) == 0 {
		t.Fatalf("unexpected empty quota.fetch groups: %+v", qResp)
	}
	bucket := qResp.Groups[0].Buckets[0]
	if bucket.RemainingFraction != 0 || !strings.Contains(bucket.Description, "nonexistent@gmail.com") {
		t.Fatalf("expected remaining=0 and unmatched account description, got %+v", bucket)
	}
}

func TestAuditFixes_MediaPreserve_PollExpired_UpdateEnabled_DataDir_ConcurrentHotReload(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("AISTUDIO2API_DATA_DIR", "")
	t.Setenv("AISTUDIO_AUTH_STATES", "")

	// 1. ParsePluginConfig without explicit data_dir must populate resolved DataDir.
	pcfg, _, err := cpa.ParsePluginConfig([]byte("auto_start: false\n"))
	if err != nil {
		t.Fatalf("ParsePluginConfig failed: %v", err)
	}
	if strings.TrimSpace(pcfg.DataDir) == "" {
		t.Fatalf("expected resolved DataDir to be populated when omitted in YAML")
	}

	// Pre-create .media file and an existing account in default accounts dir.
	accountsDir := filepath.Join(pcfg.DataDir, "accounts")
	mediaDir := filepath.Join(accountsDir, ".media")
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	keepMedia := filepath.Join(mediaDir, "keep-test-media.png")
	if err := os.WriteFile(keepMedia, []byte("precious-media-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	accDir := filepath.Join(accountsDir, "existing@gmail.com")
	if err := os.MkdirAll(accDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(accDir, "account.json"), []byte(`{"label":"existing@gmail.com","note":"keep me","enabled":true,"locale":"en-US","timezone":"America/Los_Angeles"}`), 0o600)
	_ = os.WriteFile(filepath.Join(accDir, "storage-state.json"), []byte(`{"cookies":[{"name":"SAPISID","value":"123","domain":".google.com","path":"/","expires":-1},{"name":"__Secure-1PSID","value":"456","domain":".google.com","path":"/","expires":-1}]}`), 0o600)

	p := cpa.NewPlugin(nil)
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, []byte(`{}`))
	}()
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte("waa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\nallowed_media_hosts: cdn.trusted.example\n"),
		"schema_version": pluginabi.SchemaVersion,
	})
	regRes, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq)
	if err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}
	regJSON, _ := json.Marshal(regRes)
	if !strings.Contains(string(regJSON), `"allowed_media_hosts"`) {
		t.Fatalf("expected allowed_media_hosts in registration ConfigFields")
	}

	// 2. Startup must NOT wipe existing files in <accountsDir>/.media (#5).
	if raw, err := os.ReadFile(keepMedia); err != nil || string(raw) != "precious-media-bytes" {
		t.Fatalf("expected .media file preserved on NewPluginRuntime, got %q err=%v", string(raw), err)
	}

	// 3. /status must report resolved non-empty data_dir (#15a).
	statusReq, _ := json.Marshal(pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/management/aistudio2api/status",
	})
	statusRes, err := p.HandleMethod(pluginabi.MethodManagementHandle, statusReq)
	if err != nil {
		t.Fatalf("management /status failed: %v", err)
	}
	var statusBody map[string]any
	if err := json.Unmarshal(statusRes.(pluginapi.ManagementResponse).Body, &statusBody); err != nil {
		t.Fatalf("decode /status: %v", err)
	}
	if gotDir, _ := statusBody["data_dir"].(string); strings.TrimSpace(gotDir) == "" {
		t.Fatalf("expected non-empty data_dir in /status, got %#v", statusBody)
	}

	// 4. auth.login.poll with unknown/expired state must return error, NOT existing account (#11).
	pollReq, _ := json.Marshal(pluginapi.AuthLoginPollRequest{
		Provider: cpa.ProviderID,
		State:    "expired-or-unknown-state",
	})
	pollRes, err := p.HandleMethod(pluginabi.MethodAuthLoginPoll, pollReq)
	if err != nil {
		t.Fatalf("auth.login.poll failed: %v", err)
	}
	poll := pollRes.(pluginapi.AuthLoginPollResponse)
	if poll.Status != pluginapi.AuthLoginStatusError {
		t.Fatalf("expected status=error for unknown login state, got %+v", poll)
	}

	// 5. POST /accounts/update omitting enabled must preserve enabled=true (#13).
	updReq, _ := json.Marshal(pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/aistudio2api/accounts/update",
		Body:   []byte(`{"account_id":"existing@gmail.com","note":"updated note"}`),
	})
	updRes, err := p.HandleMethod(pluginabi.MethodManagementHandle, updReq)
	if err != nil {
		t.Fatalf("accounts/update failed: %v", err)
	}
	if updRes.(pluginapi.ManagementResponse).StatusCode != http.StatusOK {
		t.Fatalf("accounts/update status=%d body=%s", updRes.(pluginapi.ManagementResponse).StatusCode, string(updRes.(pluginapi.ManagementResponse).Body))
	}
	var updBody struct {
		Account struct {
			Enabled bool   `json:"enabled"`
			Note    string `json:"note"`
		} `json:"account"`
	}
	if err := json.Unmarshal(updRes.(pluginapi.ManagementResponse).Body, &updBody); err != nil {
		t.Fatalf("decode accounts/update: %v", err)
	}
	if !updBody.Account.Enabled || updBody.Account.Note != "updated note" {
		t.Fatalf("expected enabled=true preserved and note updated, got %+v", updBody.Account)
	}

	// 6. Concurrent ApplyLiveConfig + readers must be data-race-free (#1) and update cached hide_models (Opt 3).
	rt, err := p.Runtime()
	if err != nil {
		t.Fatalf("Runtime() failed: %v", err)
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := range 10 {
				if idx%2 == 0 {
					hide := ""
					if j%2 == 1 {
						hide = "gemini-3.1-pro-preview"
					}
					reloadReq, _ := json.Marshal(map[string]any{
						"config_yaml":    []byte("waa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\nhide_models: " + hide + "\n"),
						"schema_version": pluginabi.SchemaVersion,
					})
					_, _ = p.HandleMethod(pluginabi.MethodPluginReconfigure, reloadReq)
				} else {
					_ = rt.MaxRegenerations()
					_ = rt.LoginBrowserStatus(true)
					routeReq, _ := json.Marshal(pluginapi.ModelRouteRequest{RequestedModel: "aistudio/gemini-3.1-pro-preview"})
					_, _ = p.HandleMethod(pluginabi.MethodModelRoute, routeReq)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestModelRouteStripsOneMillionContextSuffix(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	accDir := filepath.Join(tmpDir, "accounts", "one@gmail.com")
	if err := os.MkdirAll(accDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(accDir, "account.json"), []byte(`{"label":"one@gmail.com","enabled":true,"locale":"en-US","timezone":"UTC"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(accDir, "storage-state.json"), []byte(`{"cookies":[{"name":"SAPISID","value":"123","domain":".google.com","path":"/","expires":-1},{"name":"__Secure-1PSID","value":"456","domain":".google.com","path":"/","expires":-1}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p := cpa.NewPlugin(nil)
	defer func() { _, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, []byte(`{}`)) }()
	cfgYAML := []byte("data_dir: " + filepath.ToSlash(tmpDir) + "\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\n")
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    cfgYAML,
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register: %v", err)
	}

	// Prefixed [1m] model must strip [1m] in TargetModel so CPA host matches registered auth.
	prefixedReq, _ := json.Marshal(pluginapi.ModelRouteRequest{
		RequestedModel: "aistudio/gemini-3.8-flash[1m]",
	})
	rawPrefixed, err := p.HandleMethod(pluginabi.MethodModelRoute, prefixedReq)
	if err != nil {
		t.Fatalf("prefixed [1m] route failed: %v", err)
	}
	prefixed := rawPrefixed.(pluginapi.ModelRouteResponse)
	if !prefixed.Handled || prefixed.TargetModel != "gemini-3.8-flash" {
		t.Fatalf("expected prefixed [1m] route handled with TargetModel=gemini-3.8-flash, got %+v", prefixed)
	}

	// Unprefixed [1m] model must also resolve via isKnownModel and strip [1m] in TargetModel.
	unprefixedReq, _ := json.Marshal(pluginapi.ModelRouteRequest{
		RequestedModel: "gemini-3.8-flash[1m]",
	})
	rawUnprefixed, err := p.HandleMethod(pluginabi.MethodModelRoute, unprefixedReq)
	if err != nil {
		t.Fatalf("unprefixed [1m] route failed: %v", err)
	}
	unprefixed := rawUnprefixed.(pluginapi.ModelRouteResponse)
	if !unprefixed.Handled || unprefixed.TargetModel != "gemini-3.8-flash" {
		t.Fatalf("expected unprefixed [1m] route handled with TargetModel=gemini-3.8-flash, got %+v", unprefixed)
	}
}

func TestSchedulerAcrossPrioritiesAndMixedProviderFailover(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)
	_ = os.MkdirAll(filepath.Join(tmpDir, ".cli-proxy-api"), 0o700)

	for _, email := range []string{"a@example.com", "b@example.com", "c@example.com"} {
		accDir := filepath.Join(tmpDir, "accounts", email)
		_ = os.MkdirAll(accDir, 0o700)
		_ = os.WriteFile(filepath.Join(accDir, "account.json"), []byte(`{"label":"`+email+`","enabled":true,"locale":"en-US","timezone":"UTC"}`), 0o600)
		_ = os.WriteFile(filepath.Join(accDir, "storage-state.json"), []byte(`{"cookies":[{"name":"SAPISID","value":"123","domain":".google.com","path":"/","expires":-1},{"name":"__Secure-1PAPISID","value":"456","domain":".google.com","path":"/","expires":-1},{"name":"__Secure-3PAPISID","value":"789","domain":".google.com","path":"/","expires":-1}]}`), 0o600)
	}

	p := cpa.NewPlugin(nil)
	t.Cleanup(func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
	})

	cfgYAML := []byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\n")
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    cfgYAML,
		"schema_version": pluginabi.SchemaVersion,
	})
	regRes, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq)
	if err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}
	regWire, err := json.Marshal(regRes)
	if err != nil {
		t.Fatalf("marshal registration failed: %v", err)
	}
	var regParsed struct {
		Capabilities struct {
			Scheduler                 bool `json:"scheduler"`
			SchedulerAcrossPriorities bool `json:"scheduler_across_priorities"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(regWire, &regParsed); err != nil {
		t.Fatalf("unmarshal registration failed: %v", err)
	}
	if !regParsed.Capabilities.Scheduler || !regParsed.Capabilities.SchedulerAcrossPriorities {
		t.Fatalf("expected scheduler and scheduler_across_priorities capabilities enabled, got %+v", regParsed.Capabilities)
	}

	rt, err := p.Runtime()
	if err != nil {
		t.Fatalf("Runtime() failed: %v", err)
	}
	catalog := []aistudio.Model{
		{ID: "test-chat", Name: "Chat", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
		{ID: "test-other", Name: "Other", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
	}
	for _, email := range []string{"a@example.com", "b@example.com", "c@example.com"} {
		if err := rt.Pool().SetCatalog(email, aistudio.BenefitTierPro, catalog); err != nil {
			t.Fatalf("SetCatalog %s failed: %v", email, err)
		}
	}

	// Issue #22 Part A setup:
	// A@300 excluded by CPA host (not in Candidates), cooled only for test-other.
	// B@200 cooled for test-chat (2h quota cooldown).
	// C@100 ready for test-chat.
	now := time.Now()
	otherScope := aistudio.ChannelCooldownScope(aistudio.ChannelPlayground, "test-other")
	chatScope := aistudio.ChannelCooldownScope(aistudio.ChannelPlayground, "test-chat")
	if err := rt.Pool().MarkCooldownIfGeneration("a@example.com", otherScope, 1, now, now.Add(2*time.Hour), aistudio.PlanLimitKind+": quota exceeded"); err != nil {
		t.Fatalf("mark cooldown A failed: %v", err)
	}
	if err := rt.Pool().MarkCooldownIfGeneration("b@example.com", chatScope, 1, now, now.Add(2*time.Hour), aistudio.PlanLimitKind+": quota exceeded"); err != nil {
		t.Fatalf("mark cooldown B failed: %v", err)
	}

	pick := func(t *testing.T, req pluginapi.SchedulerPickRequest) pluginapi.SchedulerPickResponse {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("marshal scheduler.pick request: %v", err)
		}
		res, err := p.HandleMethod(pluginabi.MethodSchedulerPick, raw)
		if err != nil {
			t.Fatalf("scheduler.pick failed: %v", err)
		}
		wire, err := json.Marshal(res)
		if err != nil {
			t.Fatalf("marshal scheduler.pick response: %v", err)
		}
		var parsed pluginapi.SchedulerPickResponse
		if err := json.Unmarshal(wire, &parsed); err != nil {
			t.Fatalf("unmarshal scheduler.pick response: %v", err)
		}
		return parsed
	}

	candB := pluginapi.SchedulerAuthCandidate{
		ID:         "aistudio2api-b@example.com.json",
		Provider:   "aistudio2api",
		Priority:   200,
		Status:     "active",
		Attributes: map[string]string{"provider": "aistudio2api", "account_id": "b@example.com"},
	}
	candC := pluginapi.SchedulerAuthCandidate{
		ID:         "aistudio2api-c@example.com.json",
		Provider:   "aistudio2api",
		Priority:   100,
		Status:     "active",
		Attributes: map[string]string{"provider": "aistudio2api", "account_id": "c@example.com"},
	}

	t.Run("cooled higher priority tier excludes B and preserves ready lower tier C", func(t *testing.T) {
		for _, modelName := range []string{"test-chat", "test-chat[1m]", "test-chat-search"} {
			resp := pick(t, pluginapi.SchedulerPickRequest{
				Provider:   "aistudio2api",
				Providers:  []string{"aistudio2api"},
				Model:      modelName,
				Options:    pluginapi.SchedulerOptions{Metadata: map[string]any{pluginapi.SelectionIDMetadataKey: "sel-tier"}},
				Candidates: []pluginapi.SchedulerAuthCandidate{candB, candC},
			})
			if resp.Handled || resp.Reject {
				t.Fatalf("model=%s: expected Handled=false, Reject=false so host picks C, got %+v", modelName, resp)
			}
			if !slices.Equal(resp.ExcludeCandidates, []string{candB.ID}) {
				t.Fatalf("model=%s: expected ExcludeCandidates=[%s], got %v", modelName, candB.ID, resp.ExcludeCandidates)
			}
		}
	})

	t.Run("mixed route excludes cooled AI Studio candidates for both same-tier and lower-tier backups", func(t *testing.T) {
		if err := rt.Pool().MarkCooldownIfGeneration("c@example.com", chatScope, 1, now, now.Add(90*time.Minute), aistudio.DailyLimitKind+": rpd exhausted"); err != nil {
			t.Fatalf("mark cooldown C failed: %v", err)
		}
		wantExcluded := []string{candB.ID, candC.ID}
		for _, mode := range []string{"lower-tier-backup", "same-tier-backup"} {
			req := pluginapi.SchedulerPickRequest{
				Provider:   "",
				Providers:  []string{"aistudio2api", "openai-backup"},
				Model:      "test-chat",
				Options:    pluginapi.SchedulerOptions{Metadata: map[string]any{pluginapi.SelectionIDMetadataKey: "sel-mixed"}},
				Candidates: []pluginapi.SchedulerAuthCandidate{candB, candC},
			}
			if mode == "same-tier-backup" {
				req.Candidates = append(req.Candidates, pluginapi.SchedulerAuthCandidate{
					ID:       "backup-1.json",
					Provider: "openai-backup",
					Priority: 100,
					Status:   "active",
				})
			}
			resp := pick(t, req)
			if resp.Handled || resp.Reject || !slices.Equal(resp.ExcludeCandidates, wantExcluded) {
				t.Fatalf("%s: expected ExcludeCandidates=%v with Handled=false, got %+v", mode, wantExcluded, resp)
			}
		}
	})

	t.Run("AI Studio only route with full quota cooldown returns 429 and retry_after based on earliest reset", func(t *testing.T) {
		resp := pick(t, pluginapi.SchedulerPickRequest{
			Provider:   "aistudio2api",
			Providers:  []string{"aistudio2api"},
			Model:      "test-chat",
			Options:    pluginapi.SchedulerOptions{Metadata: map[string]any{pluginapi.SelectionIDMetadataKey: "sel-429"}},
			Candidates: []pluginapi.SchedulerAuthCandidate{candB, candC},
		})
		if !resp.Handled || !resp.Reject {
			t.Fatalf("expected Handled=true, Reject=true, got %+v", resp)
		}
		if resp.RejectCode != "rate_limit_exceeded" || resp.RejectHTTPStatus != http.StatusTooManyRequests {
			t.Fatalf("expected 429 rate_limit_exceeded, got code=%q status=%d (%+v)", resp.RejectCode, resp.RejectHTTPStatus, resp)
		}
		// Earliest reset is C at ~90 minutes (5400s), B is 120 minutes (7200s).
		if resp.RejectRetryAfterSeconds < 5000 || resp.RejectRetryAfterSeconds > 5500 {
			t.Fatalf("expected RejectRetryAfterSeconds near earliest reset (~5400s), got %d", resp.RejectRetryAfterSeconds)
		}
	})

	t.Run("non-quota rejections never map to 429 rate_limit_exceeded", func(t *testing.T) {
		cases := []struct {
			name       string
			reason     string
			wantCode   string
			wantStatus int
		}{
			{name: "account_rejection", reason: aistudio.AccountRejectionKind + ": HTTP 403 code 7", wantCode: "account_unavailable", wantStatus: http.StatusServiceUnavailable},
			{name: "region_rejection", reason: aistudio.RegionRejectionKind + ": unsupported region", wantCode: "region_not_supported", wantStatus: http.StatusForbidden},
			{name: "unknown_non_quota", reason: "upstream_internal_failure", wantCode: "account_unavailable", wantStatus: http.StatusServiceUnavailable},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if err := rt.Pool().ClearCooldown("b@example.com", ""); err != nil {
					t.Fatal(err)
				}
				if err := rt.Pool().ClearCooldown("c@example.com", ""); err != nil {
					t.Fatal(err)
				}
				until := time.Now().Add(10 * time.Minute)
				if err := rt.Pool().MarkCooldownIfGeneration("b@example.com", chatScope, 1, time.Now(), until, tc.reason); err != nil {
					t.Fatal(err)
				}
				if err := rt.Pool().MarkCooldownIfGeneration("c@example.com", chatScope, 1, time.Now(), until, tc.reason); err != nil {
					t.Fatal(err)
				}
				resp := pick(t, pluginapi.SchedulerPickRequest{
					Provider:   "aistudio2api",
					Providers:  []string{"aistudio2api"},
					Model:      "test-chat",
					Options:    pluginapi.SchedulerOptions{Metadata: map[string]any{pluginapi.SelectionIDMetadataKey: "sel-nonquota"}},
					Candidates: []pluginapi.SchedulerAuthCandidate{candB, candC},
				})
				if !resp.Handled || !resp.Reject {
					t.Fatalf("expected rejection for %s, got %+v", tc.name, resp)
				}
				if resp.RejectCode != tc.wantCode || resp.RejectHTTPStatus != tc.wantStatus || resp.RejectRetryAfterSeconds != 0 {
					t.Fatalf("got code=%q status=%d retryAfter=%d, want code=%q status=%d retryAfter=0", resp.RejectCode, resp.RejectHTTPStatus, resp.RejectRetryAfterSeconds, tc.wantCode, tc.wantStatus)
				}
			})
		}
	})

	t.Run("short quota cooldown (<=60s) on AI Studio only route does not reject or exclude all candidates", func(t *testing.T) {
		if err := rt.Pool().ClearCooldown("b@example.com", ""); err != nil {
			t.Fatal(err)
		}
		if err := rt.Pool().ClearCooldown("c@example.com", ""); err != nil {
			t.Fatal(err)
		}
		shortUntil := time.Now().Add(30 * time.Second)
		if err := rt.Pool().MarkCooldownIfGeneration("b@example.com", chatScope, 1, time.Now(), shortUntil, aistudio.ShortLimitKind+": rpm"); err != nil {
			t.Fatal(err)
		}
		if err := rt.Pool().MarkCooldownIfGeneration("c@example.com", chatScope, 1, time.Now(), shortUntil, aistudio.ShortLimitKind+": rpm"); err != nil {
			t.Fatal(err)
		}
		resp := pick(t, pluginapi.SchedulerPickRequest{
			Provider:   "aistudio2api",
			Providers:  []string{"aistudio2api"},
			Model:      "test-chat",
			Options:    pluginapi.SchedulerOptions{Metadata: map[string]any{pluginapi.SelectionIDMetadataKey: "sel-short"}},
			Candidates: []pluginapi.SchedulerAuthCandidate{candB, candC},
		})
		if resp.Handled || resp.Reject || len(resp.ExcludeCandidates) != 0 {
			t.Fatalf("expected short cooldown to defer without excluding all candidates, got %+v", resp)
		}
	})

	t.Run("serviceStopped excludes AI Studio on mixed route and rejects with 503 on single provider", func(t *testing.T) {
		if _, err := p.HandleMethod(pluginabi.MethodPluginQuiesce, nil); err != nil {
			t.Fatalf("plugin.quiesce failed: %v", err)
		}
		mixedResp := pick(t, pluginapi.SchedulerPickRequest{
			Provider:   "",
			Providers:  []string{"aistudio2api", "openai-backup"},
			Model:      "test-chat",
			Options:    pluginapi.SchedulerOptions{Metadata: map[string]any{pluginapi.SelectionIDMetadataKey: "sel-stop-mixed"}},
			Candidates: []pluginapi.SchedulerAuthCandidate{candB, candC},
		})
		if mixedResp.Handled || mixedResp.Reject || !slices.Equal(mixedResp.ExcludeCandidates, []string{candB.ID, candC.ID}) {
			t.Fatalf("expected stopped plugin on mixed route to exclude AI Studio candidates, got %+v", mixedResp)
		}

		soloResp := pick(t, pluginapi.SchedulerPickRequest{
			Provider:   "aistudio2api",
			Providers:  []string{"aistudio2api"},
			Model:      "test-chat",
			Options:    pluginapi.SchedulerOptions{Metadata: map[string]any{pluginapi.SelectionIDMetadataKey: "sel-stop-solo"}},
			Candidates: []pluginapi.SchedulerAuthCandidate{candB, candC},
		})
		if !soloResp.Handled || !soloResp.Reject || soloResp.RejectCode != "service_stopped" || soloResp.RejectHTTPStatus != http.StatusServiceUnavailable {
			t.Fatalf("expected stopped plugin on solo route to reject with 503 service_stopped, got %+v", soloResp)
		}
	})
}

func TestHyphenThinkingSuffixRoutingAndLowercaseThinkingLevels(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)

	p := cpa.NewPlugin(nil)
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
	}()

	cfgYAML := []byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\nroute_unprefixed_models: true\n")
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    cfgYAML,
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}

	rt, err := p.Runtime()
	if err != nil {
		t.Fatalf("Runtime() failed: %v", err)
	}
	// Seed one ready account with uppercase ThinkingLevels (matching real ListModels output)
	acc := &aistudio.Account{
		ID:     "think@example.com",
		State:  aistudio.AccountReady,
		Config: aistudio.AccountConfig{Label: "think@example.com", Enabled: true},
		Models: []aistudio.Model{
			{
				ID:             "gemini-3.8-flash",
				Name:           "Gemini 3.8 Flash",
				Methods:        []string{"generateContent", "streamGenerateContent"},
				ThinkingLevels: []string{"LOW", "MEDIUM", "HIGH"},
				Capabilities:   map[string]bool{"thinking": true, "google_search": true},
			},
			{
				ID:             "gemini-4-neon",
				Name:           "Gemini 4 Neon",
				Methods:        []string{"generateContent", "streamGenerateContent"},
				ThinkingLevels: []string{"LOW", "MEDIUM", "HIGH", "EXTRA_HIGH"},
				Capabilities:   map[string]bool{"thinking": true, "search": true},
			},
		},
	}
	if err := rt.Pool().Add(acc); err != nil {
		t.Fatalf("pool.Add failed: %v", err)
	}

	// Verify ThinkingSupport.Levels are normalized to lowercase in model.for_auth
	forAuthReq, _ := json.Marshal(pluginapi.AuthModelRequest{
		AuthProvider: "aistudio2api",
		Metadata:     map[string]any{"account_id": "think@example.com"},
	})
	forAuthRes, err := p.HandleMethod(pluginabi.MethodModelForAuth, forAuthReq)
	if err != nil {
		t.Fatalf("model.for_auth failed: %v", err)
	}
	var flashModel, neonModel, neonSearchModel *pluginapi.ModelInfo
	hasFlashSearch := false
	for _, m := range forAuthRes.(pluginapi.ModelResponse).Models {
		switch m.ID {
		case "gemini-3.8-flash":
			mc := m
			flashModel = &mc
		case "gemini-3.8-flash-search":
			hasFlashSearch = true
		case "gemini-4-neon":
			mc := m
			neonModel = &mc
		case "gemini-4-neon-search":
			mc := m
			neonSearchModel = &mc
		}
	}
	if flashModel == nil || flashModel.Thinking == nil || !slices.Equal(flashModel.Thinking.Levels, []string{"low", "medium", "high"}) {
		t.Fatalf("expected lowercased Thinking.Levels [low medium high], got %+v", flashModel)
	}
	if neonModel == nil || neonModel.Thinking == nil || !slices.Equal(neonModel.Thinking.Levels, []string{"low", "medium", "high", "xhigh"}) {
		t.Fatalf("expected EXTRA_HIGH mapped to xhigh in Thinking.Levels [low medium high xhigh], got %+v", neonModel)
	}
	if neonSearchModel == nil || neonSearchModel.Thinking == nil || !slices.Equal(neonSearchModel.Thinking.Levels, []string{"low", "medium", "high", "xhigh"}) {
		t.Fatalf("expected gemini-4-neon-search Thinking.Levels [low medium high xhigh], got %+v", neonSearchModel)
	}
	if !hasFlashSearch {
		t.Fatalf("expected gemini-3.8-flash-search registered when capability google_search is set")
	}

	route := func(model string, providers ...string) pluginapi.ModelRouteResponse {
		req, _ := json.Marshal(pluginapi.ModelRouteRequest{RequestedModel: model, AvailableProviders: providers})
		res, err := p.HandleMethod(pluginabi.MethodModelRoute, req)
		if err != nil {
			t.Fatalf("model.route(%q) failed: %v", model, err)
		}
		return res.(pluginapi.ModelRouteResponse)
	}

	cases := []struct {
		in   string
		want string
	}{
		{"gemini-3.8-flash-minimal", "gemini-3.8-flash(minimal)"},
		{"gemini-3.8-flash-low", "gemini-3.8-flash(low)"},
		{"gemini-3.8-flash-medium", "gemini-3.8-flash(medium)"},
		{"gemini-3.8-flash-high", "gemini-3.8-flash(high)"},
		{"gemini-4-neon-xhigh", "gemini-4-neon(xhigh)"},
		{"gemini-4-neon-max", "gemini-4-neon(max)"},
		{"aistudio/gemini-3.8-flash-minimal", "gemini-3.8-flash(minimal)"},
		{"gemini-3.8-flash-minimal-search", "gemini-3.8-flash-search(minimal)"},
		{"gemini-3.8-flash-search-minimal", "gemini-3.8-flash-search(minimal)"},
		{"gemini-3.8-flash-minimal[1m]", "gemini-3.8-flash(minimal)"},
	}
	for _, tc := range cases {
		got := route(tc.in)
		if !got.Handled || got.TargetModel != tc.want {
			t.Fatalf("route(%q) = %+v, want Handled=true TargetModel=%q", tc.in, got, tc.want)
		}
		// Must also route via TargetProvider when host passes non-empty AvailableProviders (real CPA behavior)
		gotHosted := route(tc.in, "aistudio2api", "antigravity")
		if !gotHosted.Handled || gotHosted.TargetKind != pluginapi.ModelRouteTargetProvider || gotHosted.Target != "aistudio2api" || gotHosted.TargetModel != tc.want {
			t.Fatalf("route(%q, hosted) = %+v, want Handled=true TargetKind=provider Target=aistudio2api TargetModel=%q", tc.in, gotHosted, tc.want)
		}
	}

	// Ordinary unprefixed base model must still defer when AvailableProviders is non-empty (no hijacking other providers)
	if baseHosted := route("gemini-3.8-flash", "aistudio2api", "antigravity"); baseHosted.Handled {
		t.Fatalf("expected plain base model with AvailableProviders to defer to host, got %+v", baseHosted)
	}

	// Unknown base with hyphen suffix must not be hijacked
	if unknown := route("unknown-model-minimal", "aistudio2api", "antigravity"); unknown.Handled {
		t.Fatalf("expected unknown model with hyphen suffix to remain unhandled, got %+v", unknown)
	}

	// Excluded base model must also block its hyphenated thinking variant
	exclForAuthReq, _ := json.Marshal(pluginapi.AuthModelRequest{
		AuthProvider: "aistudio2api",
		Metadata:     map[string]any{"account_id": "think@example.com"},
		Host: pluginapi.HostConfigSummary{
			ExcludedModels: map[string][]string{"aistudio2api": {"gemini-3.8-flash"}},
		},
	})
	if _, err := p.HandleMethod(pluginabi.MethodModelForAuth, exclForAuthReq); err != nil {
		t.Fatalf("model.for_auth exclusion setup failed: %v", err)
	}
	if blocked := route("gemini-3.8-flash-minimal", "aistudio2api"); blocked.Handled {
		t.Fatalf("expected excluded base model to block hyphenated variant, got %+v", blocked)
	}
	if allowed := route("gemini-4-neon-high", "aistudio2api"); !allowed.Handled || allowed.TargetModel != "gemini-4-neon(high)" {
		t.Fatalf("expected non-excluded model to still route, got %+v", allowed)
	}
}

func TestSearchAliasOnlyRegisteredForPrimaryGeminiModels(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("HOME", dataDir)
	t.Setenv("USERPROFILE", dataDir)

	p := cpa.NewPlugin(nil)
	defer func() { _, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil) }()

	cfgYAML := []byte("data_dir: \"" + filepath.ToSlash(dataDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\n")
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    cfgYAML,
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}

	rt, err := p.Runtime()
	if err != nil {
		t.Fatalf("Runtime() failed: %v", err)
	}
	acc := &aistudio.Account{
		ID:     "searchfilter@example.com",
		State:  aistudio.AccountReady,
		Config: aistudio.AccountConfig{Label: "searchfilter@example.com", Enabled: true},
		Models: []aistudio.Model{
			// Primary Gemini chat models -> SHOULD get -search
			{ID: "gemini-4-neon", Name: "Gemini Neon", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "google_search": true}},
			{ID: "gemini-4-hydrogen", Name: "Gemini Hydrogen", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "google_search": true}},
			{ID: "gemini-4-carbon", Name: "Gemini Carbon", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "google_search": true}},
			{ID: "gemini-helium", Name: "Gemini Helium", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "google_search": true}},
			{ID: "gemini-3.8-flash", Name: "Gemini 3.8 Flash", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "google_search": true}},
			{ID: "gemini-3.6-flash", Name: "Gemini 3.6 Flash", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "google_search": true}},
			{ID: "gemini-3.1-pro-preview", Name: "Gemini 3.1 Pro Preview", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "google_search": true}},

			// Non-primary / specialized / duplicate models -> base kept, NO -search
			{ID: "gemini-3-flash-preview", Name: "Gemini 3 Flash Preview", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "google_search": true}},
			{ID: "gemini-3.5-flash-lite", Name: "Gemini 3.5 Flash Lite", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "google_search": true}},
			{ID: "gemini-3.1-flash-lite", Name: "Gemini 3.1 Flash Lite", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "google_search": true}},
			{ID: "gemini-pro-latest", Name: "Gemini Pro Latest", Methods: []string{"generateContent"}, Details: &aistudio.ModelDetails{Alias: "Points to gemini-3.1-pro-preview"}, Capabilities: map[string]bool{"chat_model": true, "google_search": true}},
			{ID: "gemini-flash-latest", Name: "Gemini Flash Latest", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "google_search": true}},
			{ID: "gemini-3.1-flash-image", Name: "Nano Banana 2", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "image_route": true, "google_search": true}},
			{ID: "gemini-nano-banana-3", Name: "Nano Banana 3", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "image_route": true, "google_search": true}},
			{ID: "deep-research-preview-04-2026", Name: "Deep Research Preview", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "google_search": true, "interaction_agent": true, "interaction_task": true}},
			{ID: "antigravity-preview-09-2026", Name: "Antigravity Agent Preview", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "google_search": true, "interaction_agent": true, "interaction_task": true}},
			{ID: "gemini-robotics-er-2-preview", Name: "Gemini Robotics-ER 2 Preview", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "google_search": true}},
			{ID: "gemma-4-31b-it", Name: "Gemma 4 31B IT", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "google_search": true}},
		},
	}
	if err := rt.Pool().Add(acc); err != nil {
		t.Fatalf("pool.Add failed: %v", err)
	}

	forAuthReq, _ := json.Marshal(pluginapi.AuthModelRequest{
		AuthProvider: "aistudio2api",
		Metadata:     map[string]any{"account_id": "searchfilter@example.com"},
	})
	res, err := p.HandleMethod(pluginabi.MethodModelForAuth, forAuthReq)
	if err != nil {
		t.Fatalf("model.for_auth failed: %v", err)
	}
	gotIDs := make(map[string]bool)
	for _, m := range res.(pluginapi.ModelResponse).Models {
		gotIDs[m.ID] = true
	}

	wantSearch := []string{
		"gemini-4-neon-search",
		"gemini-4-hydrogen-search",
		"gemini-4-carbon-search",
		"gemini-helium-search",
		"gemini-3.8-flash-search",
		"gemini-3.6-flash-search",
		"gemini-3.1-pro-preview-search",
	}
	for _, id := range wantSearch {
		if !gotIDs[id] {
			t.Fatalf("expected primary search alias %q to be registered", id)
		}
	}

	forbidSearch := []string{
		"gemini-3-flash-preview-search",
		"gemini-3.5-flash-lite-search",
		"gemini-3.1-flash-lite-search",
		"gemini-pro-latest-search",
		"gemini-flash-latest-search",
		"gemini-3.1-flash-image-search",
		"gemini-nano-banana-3-search",
		"deep-research-preview-04-2026-search",
		"antigravity-preview-09-2026-search",
		"gemini-robotics-er-2-preview-search",
		"gemma-4-31b-it-search",
	}
	for _, id := range forbidSearch {
		if gotIDs[id] {
			t.Fatalf("did not expect non-primary search alias %q to be registered", id)
		}
		base := strings.TrimSuffix(id, "-search")
		if !gotIDs[base] {
			t.Fatalf("expected base model %q to remain registered", base)
		}
	}
}

func TestMethodMismatchReturns400AndDefaultFirstEventTimeout(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)

	// 1. Default first_event_timeout should be "45" (protects against upstream silent hangs),
	//    while explicit "off" remains honored.
	_, defaultCfg, err := cpa.ParsePluginConfig([]byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\n"))
	if err != nil {
		t.Fatalf("ParsePluginConfig(default) failed: %v", err)
	}
	if defaultCfg.FirstEventTimeout != "45" {
		t.Fatalf("expected default FirstEventTimeout=\"45\", got %q", defaultCfg.FirstEventTimeout)
	}
	_, offCfg, err := cpa.ParsePluginConfig([]byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nfirst_event_timeout: \"off\"\n"))
	if err != nil {
		t.Fatalf("ParsePluginConfig(off) failed: %v", err)
	}
	if offCfg.FirstEventTimeout != "off" {
		t.Fatalf("expected explicit FirstEventTimeout=\"off\", got %q", offCfg.FirstEventTimeout)
	}

	// 2. Calling OpenAI Chat (generateContent) on createDecision-only gemini-decision-1
	//    must return HTTP 400 (non-retryable) so CPA host does NOT poison account cooldowns.
	accDir := filepath.Join(tmpDir, "accounts", "decision@example.com")
	if err := os.MkdirAll(accDir, 0o700); err != nil {
		t.Fatalf("mkdir account dir: %v", err)
	}
	_ = os.WriteFile(filepath.Join(accDir, "account.json"), []byte(`{"label":"decision@example.com","enabled":true,"locale":"en-US","timezone":"UTC"}`), 0o600)
	_ = os.WriteFile(filepath.Join(accDir, "storage-state.json"), []byte(`{"cookies":[{"name":"SAPISID","value":"123","domain":".google.com","path":"/","expires":-1},{"name":"__Secure-1PAPISID","value":"456","domain":".google.com","path":"/","expires":-1},{"name":"__Secure-3PAPISID","value":"789","domain":".google.com","path":"/","expires":-1}]}`), 0o600)
	decisionRow := make([]any, 65)
	decisionRow[0] = "models/gemini-decision-1"
	decisionRow[3] = "Gemini Decision 1"
	decisionRow[7] = []string{"createDecision"}
	flashRow := make([]any, 65)
	flashRow[0] = "models/gemini-3.8-flash"
	flashRow[3] = "Gemini 3.8 Flash"
	flashRow[7] = []string{"generateContent", "streamGenerateContent"}
	flashRow[64] = []int{1}
	listModelsBytes, _ := json.Marshal([]any{[]any{decisionRow, flashRow}})
	catalogBytes, _ := json.Marshal(map[string]any{
		"list_models": json.RawMessage(listModelsBytes),
		"synced_at":   time.Now().UTC().Format(time.RFC3339),
	})
	_ = os.WriteFile(filepath.Join(accDir, "catalog.json"), catalogBytes, 0o600)
	rtStateBytes, _ := json.Marshal(map[string]any{
		"benefit_tier":        aistudio.BenefitTierPro,
		"catalog_fingerprint": "test-cached-decision-catalog",
	})
	_ = os.WriteFile(filepath.Join(accDir, "runtime-state.json"), rtStateBytes, 0o600)

	p := cpa.NewPlugin(nil)
	defer func() { _, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil) }()

	cfgYAML := []byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\n")
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    cfgYAML,
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}
	rt, err := p.Runtime()
	if err != nil {
		t.Fatalf("Runtime() failed: %v", err)
	}
	if _, err := rt.Admin.StartService(t.Context()); err != nil {
		t.Fatalf("StartService failed: %v", err)
	}

	chatBody := []byte(`{"model":"gemini-decision-1","messages":[{"role":"user","content":"hello"}]}`)
	execReq, _ := json.Marshal(map[string]any{
		"model":           "gemini-decision-1",
		"format":          "chat-completions",
		"payload":         chatBody,
		"auth_metadata":   map[string]any{"account_id": "decision@example.com"},
		"auth_attributes": map[string]string{"account_id": "decision@example.com"},
	})
	_, execErr := p.HandleMethod(pluginabi.MethodExecutorExecute, execReq)
	if execErr == nil {
		t.Fatalf("expected error when invoking Chat on gemini-decision-1")
	}
	var abiErr *pluginabi.Error
	if !errors.As(execErr, &abiErr) {
		t.Fatalf("expected *pluginabi.Error, got %T: %v", execErr, execErr)
	}
	if abiErr.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for method mismatch on gemini-decision-1 (must not be 404), got status=%d code=%q msg=%q", abiErr.HTTPStatus, abiErr.Code, abiErr.Message)
	}
	if abiErr.Retryable {
		t.Fatalf("expected method mismatch error Retryable=false, got true")
	}

	// 3. Truly unknown model still returns 404 Not Found.
	missingBody := []byte(`{"model":"nonexistent-model-xyz","messages":[{"role":"user","content":"hello"}]}`)
	missingReq, _ := json.Marshal(map[string]any{
		"model":           "nonexistent-model-xyz",
		"format":          "chat-completions",
		"payload":         missingBody,
		"auth_metadata":   map[string]any{"account_id": "decision@example.com"},
		"auth_attributes": map[string]string{"account_id": "decision@example.com"},
	})
	_, missingErr := p.HandleMethod(pluginabi.MethodExecutorExecute, missingReq)
	var missingABIErr *pluginabi.Error
	if !errors.As(missingErr, &missingABIErr) || missingABIErr.HTTPStatus != http.StatusNotFound {
		t.Fatalf("expected HTTP 404 for unknown model, got %+v (%v)", missingABIErr, missingErr)
	}
}

func TestManagementV8RoutesAndResourceBasePath(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)
	t.Setenv("AISTUDIO2API_NO_AUTO_BROWSER", "1")

	p := cpa.NewPlugin(nil)
	defer func() { _, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil) }()

	cfgYAML := []byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\n")
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    cfgYAML,
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}

	// Register management routes with a v8 host registration payload.
	mgmtRegReq := []byte(`{"BasePath":"/v8/management","ResourceBasePath":"/v8/resource/plugins/aistudio2api"}`)
	mgmtRegRaw, err := p.HandleMethod(pluginabi.MethodManagementRegister, mgmtRegReq)
	if err != nil {
		t.Fatalf("management.register failed: %v", err)
	}
	mgmtRegJSON, err := json.Marshal(mgmtRegRaw)
	if err != nil {
		t.Fatalf("marshal management.register: %v", err)
	}
	var parsedReg struct {
		Routes    []pluginapi.ManagementRoute `json:"routes"`
		Resources []pluginapi.ResourceRoute   `json:"resources"`
	}
	if err := json.Unmarshal(mgmtRegJSON, &parsedReg); err != nil {
		t.Fatalf("unmarshal management.register: %v", err)
	}
	if len(parsedReg.Routes) != 18 {
		t.Fatalf("expected 18 management routes, got %d", len(parsedReg.Routes))
	}
	for _, route := range parsedReg.Routes {
		if !strings.HasPrefix(route.Path, "/aistudio2api/") {
			t.Fatalf("expected relative /aistudio2api/ route path, got %q", route.Path)
		}
		if strings.Contains(route.Path, "/v0/management") || strings.Contains(route.Path, "/v8/management") {
			t.Fatalf("route path must not hardcode /v0/management or /v8/management prefix: %q", route.Path)
		}
	}

	// Dispatch must accept relative, v8 plugin-routes, v8 direct, and legacy v0 management paths.
	for _, statusPath := range []string{
		"/aistudio2api/status",
		"/v8/management/plugin-routes/aistudio2api/aistudio2api/status",
		"/v8/management/aistudio2api/status",
		"/v0/management/aistudio2api/status",
	} {
		reqRaw, _ := json.Marshal(pluginapi.ManagementRequest{
			Method: http.MethodGet,
			Path:   statusPath,
		})
		resRaw, err := p.HandleMethod(pluginabi.MethodManagementHandle, reqRaw)
		if err != nil {
			t.Fatalf("management.handle %q failed: %v", statusPath, err)
		}
		resp := resRaw.(pluginapi.ManagementResponse)
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(resp.Body), `"waa_backend":"spidermonkey"`) {
			t.Fatalf("unexpected status response for %q: status=%d body=%s", statusPath, resp.StatusCode, string(resp.Body))
		}
	}

	// Resource UI must serve HTML on both /v8/resource/plugins/... and /v0/resource/plugins/...
	for _, uiPath := range []string{
		"/v8/resource/plugins/aistudio2api/accounts",
		"/v0/resource/plugins/aistudio2api/accounts",
		"/accounts",
	} {
		reqRaw, _ := json.Marshal(pluginapi.ManagementRequest{
			Method: http.MethodGet,
			Path:   uiPath,
		})
		resRaw, err := p.HandleMethod(pluginabi.MethodManagementHandle, reqRaw)
		if err != nil {
			t.Fatalf("management.handle UI %q failed: %v", uiPath, err)
		}
		resp := resRaw.(pluginapi.ManagementResponse)
		if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Headers.Get("Content-Type"), "text/html") {
			t.Fatalf("expected text/html 200 on %q, got status=%d ct=%q", uiPath, resp.StatusCode, resp.Headers.Get("Content-Type"))
		}
	}

	// auth.login_start should use the ResourceBasePath advertised by the host.
	startRes, err := p.HandleMethod(pluginabi.MethodAuthLoginStart, []byte(`{"provider":"aistudio2api","base_url":"http://127.0.0.1:8317/v8/management/oauth/callback"}`))
	if err != nil {
		t.Fatalf("auth.login_start failed: %v", err)
	}
	if got := startRes.(pluginapi.AuthLoginStartResponse).URL; got != "http://127.0.0.1:8317/v8/resource/plugins/aistudio2api/accounts" {
		t.Fatalf("expected v8 resource URL from host ResourceBasePath, got %q", got)
	}

	// Snake_case resource_base_path must also be respected.
	if _, err := p.HandleMethod(pluginabi.MethodManagementRegister, []byte(`{"resource_base_path":"/custom/resource/plugins/aistudio2api/"}`)); err != nil {
		t.Fatalf("management.register snake_case failed: %v", err)
	}
	startRes2, err := p.HandleMethod(pluginabi.MethodAuthLoginStart, []byte(`{"provider":"aistudio2api","base_url":"http://127.0.0.1:8317/v8/management/oauth/callback"}`))
	if err != nil {
		t.Fatalf("auth.login_start (snake_case) failed: %v", err)
	}
	if got := startRes2.(pluginapi.AuthLoginStartResponse).URL; got != "http://127.0.0.1:8317/custom/resource/plugins/aistudio2api/accounts" {
		t.Fatalf("expected custom resource URL from snake_case resource_base_path, got %q", got)
	}
}

func TestWebUIResilientToOhMyCPARebasing(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)

	p := cpa.NewPlugin(nil)
	defer func() { _, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil) }()

	cfgYAML := []byte("data_dir: \"" + filepath.ToSlash(tmpDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\n")
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    cfgYAML,
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}

	reqRaw, _ := json.Marshal(pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/resource/plugins/aistudio2api/accounts",
	})
	resRaw, err := p.HandleMethod(pluginabi.MethodManagementHandle, reqRaw)
	if err != nil {
		t.Fatalf("management.handle UI failed: %v", err)
	}
	htmlBody := string(resRaw.(pluginapi.ManagementResponse).Body)

	// Exact regex used by oh-my-cpa internal/api/management_plugin_host.go rebasePluginReferences.
	pluginHostRef := regexp.MustCompile(`(^|[^A-Za-z0-9_.:/\\-])(/(?:v0/resource/plugins|v[08]/management)/)`)
	if loc := pluginHostRef.FindStringSubmatchIndex(htmlBody); loc != nil {
		t.Fatalf("WebUI HTML contains literal matched by oh-my-cpa rebasePluginReferences: %q", htmlBody[loc[0]:loc[1]])
	}

	rebasedHTML := pluginHostRef.ReplaceAllString(htmlBody, "${1}/api/v1/plugin-host${2}")
	scriptStart := strings.Index(rebasedHTML, "<script>")
	scriptEnd := strings.LastIndex(rebasedHTML, "</script>")
	if scriptStart < 0 || scriptEnd <= scriptStart {
		t.Fatalf("failed to locate inline <script> in WebUI HTML")
	}
	inlineJS := rebasedHTML[scriptStart+len("<script>") : scriptEnd]

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		return
	}
	harness := `
const vm = require('vm');
const calls = [];
const elements = new Map();
function getEl(id) {
  if (!elements.has(id)) {
    elements.set(id, { id, value: id === 'mgmtKey' ? 'test-mgmt-key' : '', textContent: '', innerHTML: '', className: '', style: {}, dataset: {}, focus() {}, setAttribute() {}, getAttribute() { return ''; }, addEventListener() {} });
  }
  return elements.get(id);
}
const ctx = {
  console, setTimeout: () => 0, clearTimeout: () => {}, setInterval: () => 0, clearInterval: () => {},
  URL, URLSearchParams, Map, Set, Date, Array, Object, String, Number, Boolean, Error, RegExp, JSON, Promise, Math,
  navigator: { language: 'en' },
  location: { origin: 'http://127.0.0.1:8080', pathname: '/api/v1/plugin-host/v0/resource/plugins/aistudio2api/accounts', search: '', hash: '', href: 'http://127.0.0.1:8080/api/v1/plugin-host/v0/resource/plugins/aistudio2api/accounts', reload() {} },
  history: { replaceState() {}, pushState() {} },
  localStorage: { getItem() { return null; }, setItem() {}, removeItem() {} },
  sessionStorage: { getItem() { return null; }, setItem() {}, removeItem() {} },
  document: {
    hidden: false,
    documentElement: { lang: 'en' },
    getElementById: getEl,
    querySelectorAll: () => [],
    addEventListener: () => {}
  },
  fetch: async (url, opts) => {
    const rawUrl = String(url);
    const rebasedUrl = /^\/v[08]\/management\//.test(rawUrl) ? '/api/v1/plugin-host' + rawUrl : rawUrl;
    calls.push({ url: rawUrl, rebasedUrl, method: (opts && opts.method) || 'GET', headers: (opts && opts.headers) || {} });
    if (rebasedUrl === '/api/v1/plugin-host/v8/management/plugins') {
      return {
        ok: true, status: 200,
        json: async () => ({
          plugins: [{
            id: 'aistudio2api',
            enabled: true,
            fused: false,
            runtime_generation: 42,
            artifact_sha256: '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef',
            management_routes: [{ method: 'GET', path: '/v0/management/aistudio2api/status' }]
          }]
        })
      };
    }
    return { ok: true, status: 200, json: async () => ({ status: { state: 'RUNNING', running: true }, accounts: [], cooldowns: [], logs: [] }) };
  }
};
ctx.window = ctx;
ctx.self = ctx;
ctx.globalThis = ctx;
vm.createContext(ctx);
vm.runInContext(process.env.WEBUI_JS, ctx);
(async () => {
  await ctx.apiCall('/aistudio2api/status');
  await ctx.apiCall('/v0/management/aistudio2api/status');
  await ctx.apiCall('/v8/management/plugin-routes/aistudio2api/aistudio2api/status');
  await ctx.apiCall('/api/v1/plugin-host/v0/management/aistudio2api/status');
  const statusCalls = calls.filter(c => c.url.includes('status'));
  for (const c of statusCalls) {
    if (c.url !== '/v8/management/plugin-routes/aistudio2api/aistudio2api/status' ||
        c.rebasedUrl !== '/api/v1/plugin-host/v8/management/plugin-routes/aistudio2api/aistudio2api/status') {
      throw new Error('unexpected status URL: ' + JSON.stringify(c));
    }
    if (c.headers['X-CPA-Plugin-Generation'] !== '42') {
      throw new Error('missing generation header: ' + JSON.stringify(c.headers));
    }
  }
  const pluginsCalls = calls.filter(c => c.url === '/v8/management/plugins');
  if (pluginsCalls.length < 1) {
    throw new Error('expected /v8/management/plugins discovery call, got: ' + JSON.stringify(calls));
  }
})().catch(err => { console.error(err); process.exit(1); });
`
	cmd := exec.Command(nodeBin, "-e", harness)
	cmd.Env = append(os.Environ(), "WEBUI_JS="+inlineJS)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("rebased WebUI JS execution failed: %v\n%s", err, string(out))
	}
}
