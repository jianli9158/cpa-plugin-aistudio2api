package cpa

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/pluginabi"
	"github.com/Mag1cFall/AIStudio2API/internal/pluginapi"
)

func testColdStartAuthJSON(t *testing.T, email, proxy string) []byte {
	t.Helper()
	payload := map[string]any{
		"type":       "aistudio2api",
		"provider":   "aistudio2api",
		"account_id": email,
		"email":      email,
		"label":      email,
		"proxy":      proxy,
		"locale":     "en-US",
		"timezone":   "UTC",
		"updated_at": "2026-01-01T00:00:00Z",
		"storage_state": map[string]any{
			"cookies": []map[string]any{
				{"name": "SAPISID", "value": "sapisid-cold", "domain": ".google.com", "path": "/", "expires": -1},
				{"name": "__Secure-1PAPISID", "value": "sapisid-cold", "domain": ".google.com", "path": "/", "expires": -1},
				{"name": "__Secure-3PAPISID", "value": "sapisid-cold", "domain": ".google.com", "path": "/", "expires": -1},
				{"name": "__Secure-1PSID", "value": "psid-1", "domain": ".google.com", "path": "/", "expires": -1},
				{"name": "__Secure-3PSID", "value": "psid-3", "domain": ".google.com", "path": "/", "expires": -1},
				{"name": "SID", "value": "sid-1", "domain": ".google.com", "path": "/", "expires": -1},
			},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal auth json: %v", err)
	}
	return raw
}

func TestColdStartModelCatalogSyncRewritesHostAuthFile(t *testing.T) {
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "data")
	hostAuthDir := filepath.Join(tmpDir, "host-auth")
	if err := os.MkdirAll(hostAuthDir, 0o700); err != nil {
		t.Fatalf("mkdir hostAuthDir: %v", err)
	}
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)

	email := "coldsync@gmail.com"
	authFileName := "aistudio2api-" + email + ".json"
	authFilePath := filepath.Join(hostAuthDir, authFileName)
	rawAuth := testColdStartAuthJSON(t, email, "http://127.0.0.1:1")
	if err := os.WriteFile(authFilePath, rawAuth, 0o600); err != nil {
		t.Fatalf("write host auth file: %v", err)
	}

	p := NewPlugin(nil)
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
	}()

	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte("data_dir: \"" + filepath.ToSlash(dataDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: true\n"),
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}

	hostCfg := pluginapi.HostConfigSummary{AuthDir: hostAuthDir}
	parseReq, _ := json.Marshal(pluginapi.AuthParseRequest{
		FileName: authFileName,
		Path:     authFilePath,
		RawJSON:  rawAuth,
		Host:     hostCfg,
	})
	if _, err := p.HandleMethod(pluginabi.MethodAuthParse, parseReq); err != nil {
		t.Fatalf("auth.parse failed: %v", err)
	}

	// Initial models.for_auth returns only the static fallback list before WAA completes.
	forAuthReq, _ := json.Marshal(pluginapi.AuthModelRequest{
		AuthID:       authFileName,
		AuthProvider: ProviderID,
		StorageJSON:  rawAuth,
		Attributes:   map[string]string{"account_id": email},
		Host:         hostCfg,
	})
	initResRaw, err := p.HandleMethod(pluginabi.MethodModelForAuth, forAuthReq)
	if err != nil {
		t.Fatalf("initial model.for_auth failed: %v", err)
	}
	initModels := initResRaw.(pluginapi.ModelResponse).Models
	for _, m := range initModels {
		if m.ID == "gemini-helium" {
			t.Fatalf("did not expect gemini-helium in initial fallback catalog")
		}
	}

	beforeBytes, err := os.ReadFile(authFilePath)
	if err != nil {
		t.Fatalf("read before host auth file: %v", err)
	}

	// Simulate background WAA model catalog sync completing with newly discovered models.
	rt, err := p.Runtime()
	if err != nil {
		t.Fatalf("Runtime() failed: %v", err)
	}
	discovered := []aistudio.Model{
		{ID: "models/gemini-3.8-flash", Name: "Gemini 3.8 Flash", Methods: []string{"generateContent"}},
		{ID: "models/gemini-helium", Name: "Gemini Helium", Methods: []string{"generateContent"}},
	}
	if err := rt.Pool().SetCatalog(email, aistudio.BenefitTierPro, discovered); err != nil {
		t.Fatalf("SetCatalog failed: %v", err)
	}
	p.onAccountModelsSynced(email)
	p.bgWG.Wait()

	afterBytes, err := os.ReadFile(authFilePath)
	if err != nil {
		t.Fatalf("read after host auth file: %v", err)
	}
	if bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf("expected host auth file to be refreshed so CPA reconciles newly discovered models")
	}

	// Re-calling model.for_auth now exposes gemini-helium.
	afterResRaw, err := p.HandleMethod(pluginabi.MethodModelForAuth, forAuthReq)
	if err != nil {
		t.Fatalf("post-sync model.for_auth failed: %v", err)
	}
	foundHelium := false
	for _, m := range afterResRaw.(pluginapi.ModelResponse).Models {
		if m.ID == "gemini-helium" {
			foundHelium = true
			break
		}
	}
	if !foundHelium {
		t.Fatalf("expected gemini-helium in post-sync model.for_auth response, got %d models", len(afterResRaw.(pluginapi.ModelResponse).Models))
	}

	// Repeating onAccountModelsSynced with an unchanged model signature must NOT rewrite the host auth file.
	p.onAccountModelsSynced(email)
	p.bgWG.Wait()
	unchangedBytes, err := os.ReadFile(authFilePath)
	if err != nil {
		t.Fatalf("read unchanged host auth file: %v", err)
	}
	if !bytes.Equal(afterBytes, unchangedBytes) {
		t.Fatalf("expected unchanged model catalog sync to skip redundant host auth write")
	}
}

func TestColdStartAuthParseAutoStartsService(t *testing.T) {
	t.Run("auto_start true triggers service launch on first auth.parse", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("HOME", tmpDir)
		t.Setenv("USERPROFILE", tmpDir)

		p := NewPlugin(nil)
		defer func() {
			_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
		}()

		regReq, _ := json.Marshal(map[string]any{
			"config_yaml":    []byte("data_dir: \"" + filepath.ToSlash(filepath.Join(tmpDir, "data")) + "\"\nwaa_backend: spidermonkey\nauto_start: true\nsync_auth_files: false\n"),
			"schema_version": pluginabi.SchemaVersion,
		})
		if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
			t.Fatalf("plugin.register failed: %v", err)
		}
		rt, err := p.Runtime()
		if err != nil {
			t.Fatalf("Runtime() failed: %v", err)
		}
		if st, _ := rt.Admin.Status(p.pluginCtx()); st.State != "STOPPED" {
			t.Fatalf("expected STOPPED with 0 accounts before auth.parse, got %s", st.State)
		}

		rawAuth := testColdStartAuthJSON(t, "autostart@gmail.com", "http://127.0.0.1:1")
		parseReq, _ := json.Marshal(pluginapi.AuthParseRequest{
			FileName: "aistudio2api-autostart@gmail.com.json",
			RawJSON:  rawAuth,
		})
		if _, err := p.HandleMethod(pluginabi.MethodAuthParse, parseReq); err != nil {
			t.Fatalf("auth.parse failed: %v", err)
		}

		deadline := time.Now().Add(3 * time.Second)
		started := false
		for time.Now().Before(deadline) {
			if st, _ := rt.Admin.Status(p.pluginCtx()); st.State != "STOPPED" {
				started = true
				break
			}
			for _, entry := range rt.RecentLogsLimited(50) {
				if entry.Message == "开始启动生成服务" {
					started = true
					break
				}
			}
			if started {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if !started {
			t.Fatalf("expected cold-start auth.parse with auto_start=true to trigger service launch")
		}
	})

	t.Run("auto_start false keeps service stopped on auth.parse", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("HOME", tmpDir)
		t.Setenv("USERPROFILE", tmpDir)

		p := NewPlugin(nil)
		defer func() {
			_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
		}()

		regReq, _ := json.Marshal(map[string]any{
			"config_yaml":    []byte("data_dir: \"" + filepath.ToSlash(filepath.Join(tmpDir, "data")) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: false\n"),
			"schema_version": pluginabi.SchemaVersion,
		})
		if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
			t.Fatalf("plugin.register failed: %v", err)
		}
		rt, err := p.Runtime()
		if err != nil {
			t.Fatalf("Runtime() failed: %v", err)
		}
		rawAuth := testColdStartAuthJSON(t, "noautostart@gmail.com", "http://127.0.0.1:1")
		parseReq, _ := json.Marshal(pluginapi.AuthParseRequest{
			FileName: "aistudio2api-noautostart@gmail.com.json",
			RawJSON:  rawAuth,
		})
		if _, err := p.HandleMethod(pluginabi.MethodAuthParse, parseReq); err != nil {
			t.Fatalf("auth.parse failed: %v", err)
		}
		time.Sleep(150 * time.Millisecond)
		if st, _ := rt.Admin.Status(p.pluginCtx()); st.State != "STOPPED" {
			t.Fatalf("expected STOPPED with auto_start=false, got %s", st.State)
		}
		for _, entry := range rt.RecentLogsLimited(50) {
			if entry.Message == "开始启动生成服务" {
				t.Fatalf("did not expect service launch when auto_start=false")
			}
		}
	})
}

func buildIssue22ListModelsFixture(t *testing.T, includeLiveRow bool) json.RawMessage {
	t.Helper()
	chatRow := make([]any, 65)
	chatRow[0] = "models/test-chat"
	chatRow[3] = "Chat"
	chatRow[7] = []string{"generateContent"}
	chatRow[64] = []int{1}

	rows := []any{chatRow}
	if includeLiveRow {
		liveRow := make([]any, 79)
		liveRow[0] = "models/test-live"
		liveRow[3] = "Live"
		liveRow[64] = []int{26}
		liveRow[78] = []any{nil, nil, nil, 2}
		rows = append(rows, liveRow)
	}
	raw, err := json.Marshal([]any{rows})
	if err != nil {
		t.Fatalf("marshal list_models fixture: %v", err)
	}
	return raw
}

func TestHotUpgradeLegacyCatalogCacheWithLiveRowPreservesChatModel(t *testing.T) {
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "data")
	hostAuthDir := filepath.Join(tmpDir, "host-auth")
	if err := os.MkdirAll(hostAuthDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)

	listModels := buildIssue22ListModelsFixture(t, true)
	writeAccountFixture := func(email string, runtimeState map[string]any, catalogJSON []byte) {
		accDir := filepath.Join(dataDir, "accounts", email)
		if err := os.MkdirAll(accDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(accDir, "account.json"), []byte(`{"label":"`+email+`","enabled":true,"locale":"en-US","timezone":"UTC"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(accDir, "storage-state.json"), []byte(`{"cookies":[{"name":"SAPISID","value":"sapisid-cold","domain":".google.com","path":"/","expires":-1},{"name":"__Secure-1PAPISID","value":"sapisid-cold","domain":".google.com","path":"/","expires":-1},{"name":"__Secure-3PAPISID","value":"sapisid-cold","domain":".google.com","path":"/","expires":-1},{"name":"__Secure-1PSID","value":"psid-1","domain":".google.com","path":"/","expires":-1},{"name":"__Secure-3PSID","value":"psid-3","domain":".google.com","path":"/","expires":-1},{"name":"SID","value":"sid-1","domain":".google.com","path":"/","expires":-1}]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		rtBytes, err := json.Marshal(runtimeState)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(accDir, "runtime-state.json"), rtBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if catalogJSON != nil {
			if err := os.WriteFile(filepath.Join(accDir, "catalog.json"), catalogJSON, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	catalogBytes, err := json.Marshal(map[string]any{
		"list_models": json.RawMessage(listModels),
		"synced_at":   time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate 1.3.0 legacy runtime-state.json: stale decoded catalog_fingerprint (computed
	// before bidiGenerateContent was added to Live rows), no catalog_source_fingerprint,
	// plus a verified ModelAccess record for test-chat.
	writeAccountFixture("b@example.com", map[string]any{
		"benefit_tier":        aistudio.BenefitTierPro,
		"catalog_fingerprint": "1300-legacy-fingerprint-without-bidiGenerateContent",
		"model_access": map[string]any{
			"test-chat": map[string]any{
				"state":      "verified",
				"checked_at": time.Now().UTC().Format(time.RFC3339),
			},
		},
	}, catalogBytes)
	writeAccountFixture("c@example.com", map[string]any{
		"benefit_tier":        aistudio.BenefitTierPro,
		"catalog_fingerprint": "1300-legacy-fingerprint-without-bidiGenerateContent",
	}, catalogBytes)
	// Negative guard 1: explicit catalog_source_fingerprint mismatch must still reject tampered cache.
	writeAccountFixture("tampered@example.com", map[string]any{
		"benefit_tier":               aistudio.BenefitTierPro,
		"catalog_fingerprint":        "mismatch-decoded",
		"catalog_source_fingerprint": "mismatch-source-fingerprint",
	}, catalogBytes)
	// Negative guard 2: account with no catalog fingerprint at all must not load orphan catalog.json.
	writeAccountFixture("orphan@example.com", map[string]any{
		"benefit_tier": aistudio.BenefitTierPro,
	}, catalogBytes)

	p := NewPlugin(nil)
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
	}()

	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte("data_dir: \"" + filepath.ToSlash(dataDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: true\n"),
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}

	hostCfg := pluginapi.HostConfigSummary{AuthDir: hostAuthDir}
	for _, email := range []string{"b@example.com", "c@example.com"} {
		rawAuth := testColdStartAuthJSON(t, email, "http://127.0.0.1:1")
		forAuthReq, _ := json.Marshal(pluginapi.AuthModelRequest{
			AuthID:       "aistudio2api-" + email + ".json",
			AuthProvider: ProviderID,
			StorageJSON:  rawAuth,
			Attributes:   map[string]string{"account_id": email},
			Host:         hostCfg,
		})
		resRaw, err := p.HandleMethod(pluginabi.MethodModelForAuth, forAuthReq)
		if err != nil {
			t.Fatalf("model.for_auth(%s) failed: %v", email, err)
		}
		models := resRaw.(pluginapi.ModelResponse).Models
		hasChat := false
		hasLiveWithBidi := false
		hasFallbackArgon := false
		for _, m := range models {
			switch m.ID {
			case "test-chat":
				hasChat = true
			case "test-live":
				if slices.Contains(m.SupportedGenerationMethods, "bidiGenerateContent") {
					hasLiveWithBidi = true
				}
			case "gemini-4-argon":
				hasFallbackArgon = true
			}
		}
		if !hasChat {
			t.Fatalf("account %s dropped test-chat after hot upgrade from 1.3.0 catalog fixture; models=%+v", email, models)
		}
		if !hasLiveWithBidi {
			t.Fatalf("account %s expected migrated test-live with bidiGenerateContent, got models=%+v", email, models)
		}
		if hasFallbackArgon {
			t.Fatalf("account %s unexpectedly fell back to defaultFallbackModels()", email)
		}
	}

	// Verify negative guards did not load mismatched/orphan catalog caches into Account.Models.
	rt, err := p.Runtime()
	if err != nil {
		t.Fatal(err)
	}
	for _, guardID := range []string{"tampered@example.com", "orphan@example.com"} {
		acc, ok := rt.Pool().AccountSnapshotByID(guardID)
		if !ok {
			t.Fatalf("expected account %s in pool", guardID)
		}
		if len(acc.Models) != 0 {
			t.Fatalf("expected %s to reject mismatched/orphan catalog cache, got %d models", guardID, len(acc.Models))
		}
	}

	// Verify subsequent SaveCatalogCache + SetCatalog preserves test-chat ModelAccess eligibility
	// and writes catalog_source_fingerprint so future decoder changes remain immune.
	accB, ok := rt.Pool().AccountSnapshotByID("b@example.com")
	if !ok {
		t.Fatal("missing b@example.com")
	}
	if err := rt.Pool().SetCatalog("b@example.com", aistudio.BenefitTierPro, accB.Models); err != nil {
		t.Fatalf("SetCatalog(b) failed: %v", err)
	}
	if err := rt.Pool().SaveCatalogCache("b@example.com", listModels); err != nil {
		t.Fatalf("SaveCatalogCache(b) failed: %v", err)
	}
	rtDiskRaw, err := os.ReadFile(filepath.Join(dataDir, "accounts", "b@example.com", "runtime-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rtDisk struct {
		CatalogSourceFingerprint string                 `json:"catalog_source_fingerprint"`
		ModelAccess              map[string]interface{} `json:"model_access"`
	}
	if err := json.Unmarshal(rtDiskRaw, &rtDisk); err != nil {
		t.Fatal(err)
	}
	if rtDisk.CatalogSourceFingerprint == "" {
		t.Fatalf("expected catalog_source_fingerprint persisted in runtime-state.json")
	}
	if _, preserved := rtDisk.ModelAccess["test-chat"]; !preserved {
		t.Fatalf("expected test-chat ModelAccess eligibility record preserved across migration, got %+v", rtDisk.ModelAccess)
	}
}

func TestDelayedDiscoveryCoalescesAndRecoversPerAccountRegistration(t *testing.T) {
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "data")
	hostAuthDir := filepath.Join(tmpDir, "host-auth")
	if err := os.MkdirAll(hostAuthDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)

	email := "delayed@example.com"
	customAuthFile := "custom-aistudio-delayed.json"
	authFilePath := filepath.Join(hostAuthDir, customAuthFile)
	rawAuth := testColdStartAuthJSON(t, email, "http://127.0.0.1:1")
	if err := os.WriteFile(authFilePath, rawAuth, 0o600); err != nil {
		t.Fatal(err)
	}

	p := NewPlugin(nil)
	defer func() {
		_, _ = p.HandleMethod(pluginabi.MethodPluginShutdown, nil)
	}()

	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte("data_dir: \"" + filepath.ToSlash(dataDir) + "\"\nwaa_backend: spidermonkey\nauto_start: false\nsync_auth_files: true\n"),
		"schema_version": pluginabi.SchemaVersion,
	})
	if _, err := p.HandleMethod(pluginabi.MethodPluginRegister, regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}

	// Call model.for_auth directly (without prior auth.parse) with a custom host auth filename.
	hostCfg := pluginapi.HostConfigSummary{AuthDir: hostAuthDir}
	forAuthReq, _ := json.Marshal(pluginapi.AuthModelRequest{
		AuthID:       customAuthFile,
		AuthProvider: ProviderID,
		StorageJSON:  rawAuth,
		Attributes:   map[string]string{"account_id": email},
		Host:         hostCfg,
	})
	initRaw, err := p.HandleMethod(pluginabi.MethodModelForAuth, forAuthReq)
	if err != nil {
		t.Fatalf("initial model.for_auth failed: %v", err)
	}
	for _, m := range initRaw.(pluginapi.ModelResponse).Models {
		if m.ID == "test-chat" {
			t.Fatalf("did not expect test-chat before delayed discovery")
		}
	}

	beforeBytes, err := os.ReadFile(authFilePath)
	if err != nil {
		t.Fatal(err)
	}

	rt, err := p.Runtime()
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Pool().SetCatalog(email, aistudio.BenefitTierPro, []aistudio.Model{
		{ID: "test-chat", Name: "Chat", Methods: []string{"generateContent"}},
	}); err != nil {
		t.Fatalf("SetCatalog failed: %v", err)
	}

	// Trigger a burst of concurrent notifications; coalescer must reconcile once without races or reload loops.
	var burstWG sync.WaitGroup
	for range 8 {
		burstWG.Add(1)
		go func() {
			defer burstWG.Done()
			p.onAccountModelsSynced(email)
		}()
	}
	burstWG.Wait()
	p.bgWG.Wait()

	afterBytes, err := os.ReadFile(authFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf("expected custom host auth file %s to be updated on delayed discovery", customAuthFile)
	}

	// Re-calling model.for_auth now exposes test-chat, and repeating notifications does not rewrite disk.
	afterRaw, err := p.HandleMethod(pluginabi.MethodModelForAuth, forAuthReq)
	if err != nil {
		t.Fatalf("post-discovery model.for_auth failed: %v", err)
	}
	foundChat := false
	for _, m := range afterRaw.(pluginapi.ModelResponse).Models {
		if m.ID == "test-chat" {
			foundChat = true
			break
		}
	}
	if !foundChat {
		t.Fatalf("expected test-chat after delayed discovery, got %+v", afterRaw.(pluginapi.ModelResponse).Models)
	}

	p.onAccountModelsSynced(email)
	p.bgWG.Wait()
	steadyBytes, err := os.ReadFile(authFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterBytes, steadyBytes) {
		t.Fatalf("expected no reload loop when catalog signature is unchanged")
	}
}
