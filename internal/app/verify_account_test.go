package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

type captureVerifyDriver struct {
	gotFingerprint []byte
	gotCookies     []aistudio.StateCookie
	gotLocale      string
	gotTimezone    string
	gotProxy       string
	rotatedCookies []aistudio.StateCookie
}

func (d *captureVerifyDriver) Login(context.Context, aistudio.IsolatedLoginRequest) (aistudio.IsolatedLoginResult, error) {
	return aistudio.IsolatedLoginResult{}, nil
}

func (d *captureVerifyDriver) Verify(ctx context.Context, req aistudio.AccountVerifyRequest) (bool, error) {
	raw, err := os.ReadFile(filepath.Join(req.Directory, "camoufox-fingerprint.json"))
	if err != nil {
		return true, err
	}
	d.gotFingerprint = raw
	d.gotCookies = append([]aistudio.StateCookie(nil), req.StorageState.Cookies...)
	d.gotLocale = req.Locale
	d.gotTimezone = req.Timezone
	d.gotProxy = req.Proxy
	if req.CheckVerification != nil {
		return req.CheckVerification(ctx, aistudio.StorageState{Cookies: d.rotatedCookies})
	}
	return false, nil
}

func TestVerifyAccountReusesPersistedFingerprintAndSyncsCookies(t *testing.T) {
	accountDir := t.TempDir()
	storagePath := filepath.Join(accountDir, "storage-state.json")
	origFP, err := camoufoxnative.AccountFingerprint(camoufoxnative.Options{
		StorageStatePath: storagePath,
		Locale:           "ja-JP",
		Timezone:         "Asia/Tokyo",
	})
	if err != nil || len(origFP) == 0 {
		t.Fatalf("seed AccountFingerprint failed: %v", err)
	}
	origFPBytes, err := os.ReadFile(filepath.Join(accountDir, "camoufox-fingerprint.json"))
	if err != nil {
		t.Fatal(err)
	}

	origState := `{"cookies":[{"name":"SAPISID","value":"orig-val","domain":".google.com","path":"/","expires":-1,"secure":true,"sameSite":"None"},{"name":"__Secure-1PAPISID","value":"p1","domain":".google.com","path":"/","expires":-1,"secure":true,"sameSite":"None"},{"name":"__Secure-3PAPISID","value":"p3","domain":".google.com","path":"/","expires":-1,"secure":true,"sameSite":"None"}],"origins":[]}`
	if err := os.WriteFile(storagePath, []byte(origState), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := aistudio.LoadStorageState(storagePath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := aistudio.DefaultAccountConfig("verify@example.com")
	cfg.Locale = "ja-JP"
	cfg.Timezone = "Asia/Tokyo"
	cfg.Proxy = "http://127.0.0.1:7890"
	account := &aistudio.Account{
		ID:           "verify@example.com",
		Directory:    accountDir,
		StoragePath:  storagePath,
		RuntimePath:  filepath.Join(accountDir, "runtime-state.json"),
		StorageState: loaded,
		Config:       cfg,
	}
	pool := aistudio.NewAccountPool([]*aistudio.Account{account}, 1)
	if err := pool.MarkRestricted(account.ID, &camoufoxnative.AccessDenial{
		URL: camoufoxnative.AccountVerificationURL,
		Err: camoufoxnative.ErrAccountVerification,
	}); err != nil {
		t.Fatal(err)
	}

	rotated := []aistudio.StateCookie{
		{Name: "SAPISID", Value: "rotated-val", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "None"},
		{Name: "__Secure-1PAPISID", Value: "p1", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "None"},
		{Name: "__Secure-3PAPISID", Value: "p3", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "None"},
	}
	driver := &captureVerifyDriver{rotatedCookies: rotated}

	// Verify that PersistAccountFingerprint + VerifyAccount passes exact persisted fingerprint, cookies, locale, timezone, and proxy
	verifyDir := t.TempDir()
	if err := camoufoxnative.PersistAccountFingerprint(account.Directory, verifyDir); err != nil {
		t.Fatalf("PersistAccountFingerprint failed: %v", err)
	}
	pending, err := driver.Verify(context.Background(), aistudio.AccountVerifyRequest{
		Directory:    verifyDir,
		StorageState: loaded,
		Locale:       cfg.Locale,
		Timezone:     cfg.Timezone,
		Proxy:        cfg.Proxy,
	})
	if err != nil || pending {
		t.Fatalf("Verify failed: pending=%v err=%v", pending, err)
	}
	if string(driver.gotFingerprint) != string(origFPBytes) {
		t.Fatalf("Verify must reuse the exact persisted camoufox-fingerprint.json")
	}
	if driver.gotLocale != "ja-JP" || driver.gotTimezone != "Asia/Tokyo" || driver.gotProxy != "http://127.0.0.1:7890" {
		t.Fatalf("unexpected verify env: locale=%q tz=%q proxy=%q", driver.gotLocale, driver.gotTimezone, driver.gotProxy)
	}
	if len(driver.gotCookies) != 3 || driver.gotCookies[0].Value != "orig-val" {
		t.Fatalf("expected existing account cookies preloaded, got %+v", driver.gotCookies)
	}
	if !signingCookiesChanged(loaded.Cookies, rotated) {
		t.Fatalf("expected signingCookiesChanged=true when SAPISID rotated")
	}
	if signingCookiesChanged(loaded.Cookies, loaded.Cookies) {
		t.Fatalf("expected signingCookiesChanged=false for identical cookies")
	}

	// Verify syncVerifiedCookies writes rotated cookies without touching camoufox-fingerprint.json
	admin := &runtimeAdmin{
		pool: pool,
		workers: &accountWorkerManager{
			accounts: map[string]*accountWorker{
				account.ID: {id: account.ID, label: account.ID},
			},
		},
	}
	if err := admin.syncVerifiedCookies(context.Background(), account.ID, aistudio.StorageState{Cookies: rotated}); err != nil {
		t.Fatalf("syncVerifiedCookies failed: %v", err)
	}
	reloaded, err := aistudio.LoadStorageState(storagePath)
	if err != nil {
		t.Fatal(err)
	}
	foundRotated := false
	for _, c := range reloaded.Cookies {
		if c.Name == "SAPISID" && c.Value == "rotated-val" {
			foundRotated = true
		}
	}
	if !foundRotated {
		t.Fatalf("expected rotated SAPISID persisted to storage-state.json, got %+v", reloaded.Cookies)
	}
	afterFPBytes, err := os.ReadFile(filepath.Join(accountDir, "camoufox-fingerprint.json"))
	if err != nil || strings.TrimSpace(string(afterFPBytes)) != strings.TrimSpace(string(origFPBytes)) {
		t.Fatalf("persisted camoufox-fingerprint.json must remain unchanged after verify cookie sync")
	}
}

func TestPrepareReloginStorageState(t *testing.T) {
	state := aistudio.StorageState{
		Cookies: []aistudio.StateCookie{
			{Name: "ACCOUNT_CHOOSER", Value: "chooser", Domain: "accounts.google.com", Path: "/"},
			{Name: "LSID", Value: "lsid", Domain: "accounts.google.com", Path: "/"},
			{Name: "SMSV", Value: "smsv", Domain: "accounts.google.com", Path: "/"},
			{Name: "NID", Value: "nid", Domain: ".google.com", Path: "/"},
			{Name: "SID", Value: "stale-sid", Domain: ".google.com", Path: "/"},
			{Name: "SAPISID", Value: "stale-sapisid", Domain: ".google.com", Path: "/"},
			{Name: "__Secure-1PSID", Value: "stale-1psid", Domain: ".google.com", Path: "/"},
		},
		Origins: []aistudio.StorageOrigin{{Origin: "https://aistudio.google.com"}},
	}

	// Ready account keeps full session state
	full := prepareReloginStorageState(state, false)
	if len(full.Cookies) != len(state.Cookies) || len(full.Origins) != 1 {
		t.Fatalf("expected full cookies preserved for active account, got %d cookies", len(full.Cookies))
	}

	// Expired (auth_required) account drops stale .google.com session cookies while retaining accounts.google.com + NID
	cleaned := prepareReloginStorageState(state, true)
	names := make(map[string]bool, len(cleaned.Cookies))
	for _, c := range cleaned.Cookies {
		names[c.Name] = true
	}
	for _, mustKeep := range []string{"ACCOUNT_CHOOSER", "LSID", "SMSV", "NID"} {
		if !names[mustKeep] {
			t.Fatalf("expected %s retained during auth_required relogin, got %+v", mustKeep, names)
		}
	}
	for _, mustDrop := range []string{"SID", "SAPISID", "__Secure-1PSID"} {
		if names[mustDrop] {
			t.Fatalf("expected stale %s dropped during auth_required relogin, got %+v", mustDrop, names)
		}
	}
}
