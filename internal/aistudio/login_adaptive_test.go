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
