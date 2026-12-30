package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

type stubLoginDriver struct {
	called int
	result IsolatedLoginResult
	err    error
}

func (s *stubLoginDriver) Login(_ context.Context, _ IsolatedLoginRequest) (IsolatedLoginResult, error) {
	s.called++
	return s.result, s.err
}

func sampleStorageJSON(t *testing.T) []byte {
	t.Helper()
	raw, err := json.Marshal(StorageState{
		Cookies: []StateCookie{{
			Name:     "SAPISID",
			Value:    "token",
			Domain:   ".google.com",
			Path:     "/",
			Expires:  -1,
			Secure:   true,
			SameSite: "None",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestAdaptiveLoginDriverAutoUsesCamoufoxWhenAvailable(t *testing.T) {
	chrome := &stubLoginDriver{}
	driver, err := NewAdaptiveLoginDriver(AdaptiveLoginOptions{Mode: LoginBrowserAuto})
	if err != nil {
		t.Fatal(err)
	}
	driver.chromeDriver = chrome
	driver.detectCamoufox = func(camoufoxnative.DetectOptions) (camoufoxnative.LocalInstallation, bool, error) {
		return camoufoxnative.LocalInstallation{
			BuildInfo: camoufoxnative.BuildInfo{Path: "/opt/camoufox/camoufox", Version: camoufoxnative.BuiltinRelease, FirefoxMajor: 159, Builtin: true, SameMajor: true},
			Source:    "app_dir",
		}, true, nil
	}
	var gotLocale, gotTZ string
	driver.camoufoxLogin = func(_ context.Context, opts camoufoxnative.LoginOptions) (camoufoxnative.LoginResult, error) {
		gotLocale, gotTZ = opts.Locale, opts.Timezone
		return camoufoxnative.LoginResult{
			StorageStateJSON: sampleStorageJSON(t),
			Email:            "fox@gmail.com",
			VerifiedAt:       time.Now().UTC(),
		}, nil
	}

	res, err := driver.Login(context.Background(), IsolatedLoginRequest{
		Directory: t.TempDir(),
		Locale:    "ja-JP",
		Timezone:  "Asia/Tokyo",
	})
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	if chrome.called != 0 {
		t.Fatalf("chrome fallback should not be called when Camoufox succeeds")
	}
	if res.Email != "fox@gmail.com" || gotLocale != "ja-JP" || gotTZ != "Asia/Tokyo" {
		t.Fatalf("unexpected login result or locale/tz forwarding: email=%q locale=%q tz=%q", res.Email, gotLocale, gotTZ)
	}
	ext, ok, err := res.StorageState.AuthExtension()
	if err != nil || !ok || ext.Source.Browser != "camoufox" || ext.Source.Email != "fox@gmail.com" {
		t.Fatalf("expected AuthSource.Browser=camoufox, got %+v (ok=%v err=%v)", ext, ok, err)
	}
}

func TestAdaptiveLoginDriverAutoFallsBackToChromeWhenMissingOrLaunchFails(t *testing.T) {
	chrome := &stubLoginDriver{result: IsolatedLoginResult{Email: "chrome@gmail.com"}}
	driver, err := NewAdaptiveLoginDriver(AdaptiveLoginOptions{Mode: LoginBrowserAuto})
	if err != nil {
		t.Fatal(err)
	}
	driver.chromeDriver = chrome

	// Case 1: Camoufox missing -> fallback to Chrome
	driver.detectCamoufox = func(camoufoxnative.DetectOptions) (camoufoxnative.LocalInstallation, bool, error) {
		return camoufoxnative.LocalInstallation{}, false, nil
	}
	res, err := driver.Login(context.Background(), IsolatedLoginRequest{Directory: t.TempDir()})
	if err != nil || res.Email != "chrome@gmail.com" || chrome.called != 1 {
		t.Fatalf("expected Chrome fallback when Camoufox missing, got res=%+v err=%v calls=%d", res, err, chrome.called)
	}

	// Case 2: Camoufox fails pre-session startup (*LaunchError) -> fallback to Chrome
	driver.detectCamoufox = func(camoufoxnative.DetectOptions) (camoufoxnative.LocalInstallation, bool, error) {
		return camoufoxnative.LocalInstallation{BuildInfo: camoufoxnative.BuildInfo{Path: "/broken/camoufox"}}, true, nil
	}
	driver.camoufoxLogin = func(context.Context, camoufoxnative.LoginOptions) (camoufoxnative.LoginResult, error) {
		return camoufoxnative.LoginResult{}, &camoufoxnative.LaunchError{Err: errors.New("missing libgtk-3.so")}
	}
	res, err = driver.Login(context.Background(), IsolatedLoginRequest{Directory: t.TempDir()})
	if err != nil || res.Email != "chrome@gmail.com" || chrome.called != 2 {
		t.Fatalf("expected Chrome fallback on LaunchError, got res=%+v err=%v calls=%d", res, err, chrome.called)
	}
}

func TestAdaptiveLoginDriverAutoDoesNotFallbackWhenUserClosesWindowOrNoDisplay(t *testing.T) {
	chrome := &stubLoginDriver{result: IsolatedLoginResult{Email: "chrome@gmail.com"}}
	driver, err := NewAdaptiveLoginDriver(AdaptiveLoginOptions{Mode: LoginBrowserAuto})
	if err != nil {
		t.Fatal(err)
	}
	driver.chromeDriver = chrome
	driver.detectCamoufox = func(camoufoxnative.DetectOptions) (camoufoxnative.LocalInstallation, bool, error) {
		return camoufoxnative.LocalInstallation{BuildInfo: camoufoxnative.BuildInfo{Path: "/ok/camoufox"}}, true, nil
	}

	for _, testErr := range []error{
		errors.New("登录窗口已关闭，登录没有完成"),
		camoufoxnative.ErrNoDisplay,
		context.Canceled,
	} {
		driver.camoufoxLogin = func(context.Context, camoufoxnative.LoginOptions) (camoufoxnative.LoginResult, error) {
			return camoufoxnative.LoginResult{}, testErr
		}
		_, err := driver.Login(context.Background(), IsolatedLoginRequest{Directory: t.TempDir()})
		if err == nil {
			t.Fatalf("expected error %v to propagate without Chrome fallback", testErr)
		}
		if chrome.called != 0 {
			t.Fatalf("chrome must NOT be invoked for %v", testErr)
		}
	}
}

func TestAdaptiveLoginDriverStrictCamoufoxAndForcedChromeModes(t *testing.T) {
	chrome := &stubLoginDriver{result: IsolatedLoginResult{Email: "chrome@gmail.com"}}
	driver, err := NewAdaptiveLoginDriver(AdaptiveLoginOptions{Mode: LoginBrowserCamoufox})
	if err != nil {
		t.Fatal(err)
	}
	driver.chromeDriver = chrome
	driver.detectCamoufox = func(camoufoxnative.DetectOptions) (camoufoxnative.LocalInstallation, bool, error) {
		return camoufoxnative.LocalInstallation{}, false, nil
	}
	_, err = driver.Login(context.Background(), IsolatedLoginRequest{Directory: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "不会自动下载") {
		t.Fatalf("expected actionable zero-download error in strict camoufox mode, got %v", err)
	}
	if chrome.called != 0 {
		t.Fatalf("chrome must not be called in strict camoufox mode")
	}

	// Switch live to forced chrome mode
	detectCalled := 0
	driver.detectCamoufox = func(camoufoxnative.DetectOptions) (camoufoxnative.LocalInstallation, bool, error) {
		detectCalled++
		return camoufoxnative.LocalInstallation{BuildInfo: camoufoxnative.BuildInfo{Path: "/opt/camoufox"}}, true, nil
	}
	driver.UpdateConfig(LoginBrowserChrome, "", nil)
	res, err := driver.Login(context.Background(), IsolatedLoginRequest{Directory: t.TempDir()})
	if err != nil || res.Email != "chrome@gmail.com" || chrome.called != 1 || detectCalled != 0 {
		t.Fatalf("forced chrome mode failed: res=%+v err=%v chromeCalls=%d detectCalls=%d", res, err, chrome.called, detectCalled)
	}
}

func TestAdaptiveLoginDriverHTTPFallbackEmailResolution(t *testing.T) {
	driver, err := NewAdaptiveLoginDriver(AdaptiveLoginOptions{Mode: LoginBrowserAuto})
	if err != nil {
		t.Fatal(err)
	}
	driver.detectCamoufox = func(camoufoxnative.DetectOptions) (camoufoxnative.LocalInstallation, bool, error) {
		return camoufoxnative.LocalInstallation{BuildInfo: camoufoxnative.BuildInfo{Path: "/ok/camoufox"}}, true, nil
	}
	driver.camoufoxLogin = func(context.Context, camoufoxnative.LoginOptions) (camoufoxnative.LoginResult, error) {
		return camoufoxnative.LoginResult{StorageStateJSON: sampleStorageJSON(t), Email: ""}, nil
	}
	driver.resolveEmail = func(context.Context, *StorageState, string) (string, error) {
		return "Resolved@Gmail.com", nil
	}

	res, err := driver.Login(context.Background(), IsolatedLoginRequest{Directory: t.TempDir()})
	if err != nil || res.Email != "resolved@gmail.com" {
		t.Fatalf("expected HTTP-resolved email, got res=%+v err=%v", res, err)
	}
}

func TestAdaptiveLoginDriverReloginForwardsSavedSessionToCamoufox(t *testing.T) {
	driver, err := NewAdaptiveLoginDriver(AdaptiveLoginOptions{Mode: LoginBrowserAuto})
	if err != nil {
		t.Fatal(err)
	}
	driver.detectCamoufox = func(camoufoxnative.DetectOptions) (camoufoxnative.LocalInstallation, bool, error) {
		return camoufoxnative.LocalInstallation{
			BuildInfo: camoufoxnative.BuildInfo{Path: "/opt/camoufox/camoufox", Version: camoufoxnative.BuiltinRelease, FirefoxMajor: 159},
			Source:    "camoufox_cache",
		}, true, nil
	}
	var gotOpts camoufoxnative.LoginOptions
	driver.camoufoxLogin = func(_ context.Context, opts camoufoxnative.LoginOptions) (camoufoxnative.LoginResult, error) {
		gotOpts = opts
		return camoufoxnative.LoginResult{
			StorageStateJSON: sampleStorageJSON(t),
			Email:            "reuse@gmail.com",
			PageURL:          "https://aistudio.google.com/u/1/prompts/new_chat",
			VerifiedAt:       time.Now().UTC(),
		}, nil
	}

	res, err := driver.Login(context.Background(), IsolatedLoginRequest{
		Directory:    t.TempDir(),
		Email:        "reuse@gmail.com",
		AuthUser:     1,
		ReuseSession: true,
		StorageState: StorageState{
			Cookies: []StateCookie{{Name: "ACCOUNT_CHOOSER", Value: "saved", Domain: "accounts.google.com", Path: "/", Expires: -1, Secure: true}},
		},
	})
	if err != nil {
		t.Fatalf("Login(ReuseSession=true) failed: %v", err)
	}
	if !gotOpts.ReuseSession || gotOpts.Email != "reuse@gmail.com" || gotOpts.AuthUser != 1 || !strings.Contains(string(gotOpts.StorageStateJSON), "ACCOUNT_CHOOSER") {
		t.Fatalf("expected relogin session options forwarded to Camoufox, got %+v", gotOpts)
	}
	if res.PageURL != "https://aistudio.google.com/u/1/prompts/new_chat" {
		t.Fatalf("expected PageURL preserved in IsolatedLoginResult, got %q", res.PageURL)
	}
}

type stubVerifyDriver struct {
	called  int
	pending bool
	err     error
}

func (s *stubVerifyDriver) Verify(_ context.Context, _ AccountVerifyRequest) (bool, error) {
	s.called++
	return s.pending, s.err
}

func TestAdaptiveLoginDriverVerifyUsesCamoufoxFirstAndFallsBackSafely(t *testing.T) {
	chrome := &stubVerifyDriver{pending: false}
	driver, err := NewAdaptiveLoginDriver(AdaptiveLoginOptions{Mode: LoginBrowserAuto})
	if err != nil {
		t.Fatal(err)
	}
	driver.chromeVerifier = chrome

	var receivedDir string
	var receivedCookies []byte
	driver.detectCamoufox = func(camoufoxnative.DetectOptions) (camoufoxnative.LocalInstallation, bool, error) {
		return camoufoxnative.LocalInstallation{
			BuildInfo: camoufoxnative.BuildInfo{Path: "/opt/camoufox/camoufox", Version: camoufoxnative.BuiltinRelease},
			Source:    "aistudio2api_desktop",
		}, true, nil
	}
	driver.camoufoxVerify = func(ctx context.Context, opts camoufoxnative.VerifyOptions) (bool, error) {
		receivedDir = opts.Directory
		receivedCookies = opts.StorageStateJSON
		if opts.CheckVerification != nil {
			return opts.CheckVerification(ctx, opts.StorageStateJSON)
		}
		return false, nil
	}

	dir := t.TempDir()
	var checkedCookies int
	pending, err := driver.Verify(context.Background(), AccountVerifyRequest{
		Directory: dir,
		StorageState: StorageState{
			Cookies: []StateCookie{{Name: "SAPISID", Value: "tok", Domain: ".google.com", Path: "/", Secure: true}},
		},
		Locale:   "ja-JP",
		Timezone: "Asia/Tokyo",
		CheckVerification: func(_ context.Context, st StorageState) (bool, error) {
			checkedCookies = len(st.Cookies)
			return false, nil
		},
	})
	if err != nil || pending || chrome.called != 0 {
		t.Fatalf("expected Camoufox verify success without Chrome fallback: pending=%v err=%v chromeCalls=%d", pending, err, chrome.called)
	}
	if receivedDir != dir || !strings.Contains(string(receivedCookies), "SAPISID") || checkedCookies != 1 {
		t.Fatalf("expected fingerprint dir and cookies forwarded: dir=%q cookies=%d", receivedDir, checkedCookies)
	}

	// LaunchError in auto mode -> fallback to Chrome
	driver.camoufoxVerify = func(context.Context, camoufoxnative.VerifyOptions) (bool, error) {
		return true, &camoufoxnative.LaunchError{Err: errors.New("broken binary")}
	}
	pending, err = driver.Verify(context.Background(), AccountVerifyRequest{
		Directory:    dir,
		StorageState: StorageState{Cookies: []StateCookie{{Name: "SAPISID", Value: "tok", Domain: ".google.com", Path: "/"}}},
	})
	if err != nil || pending || chrome.called != 1 {
		t.Fatalf("expected Chrome fallback on LaunchError: pending=%v err=%v chromeCalls=%d", pending, err, chrome.called)
	}

	// ErrNoDisplay in auto mode -> NO Chrome fallback
	driver.camoufoxVerify = func(context.Context, camoufoxnative.VerifyOptions) (bool, error) {
		return true, camoufoxnative.ErrNoDisplay
	}
	_, err = driver.Verify(context.Background(), AccountVerifyRequest{
		Directory:    dir,
		StorageState: StorageState{Cookies: []StateCookie{{Name: "SAPISID", Value: "tok", Domain: ".google.com", Path: "/"}}},
	})
	if !errors.Is(err, camoufoxnative.ErrNoDisplay) || chrome.called != 1 {
		t.Fatalf("expected ErrNoDisplay without Chrome fallback: err=%v chromeCalls=%d", err, chrome.called)
	}
}
