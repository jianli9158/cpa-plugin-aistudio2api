package cpa

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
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
