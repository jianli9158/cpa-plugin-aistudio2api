package camoufoxnative

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestBuildLoginLaunchConfigAdaptsVersionAndFontsWithoutMutatingSaved(t *testing.T) {
	base := map[string]any{
		"navigator.userAgent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:159.0) Gecko/20100101 Firefox/159.0",
		"headers.User-Agent":  "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:159.0) Gecko/20100101 Firefox/159.0",
		"navigator.language":  "ja-JP",
		"fonts":               []string{"Segoe UI", "Arial"},
		"window.outerHeight":  900,
	}
	prof := &AccountProfile{
		ColorScheme:      "dark",
		AudioSampleRate:  44100,
		AudioMaxChannels: 6,
	}

	// Non-Windows host with daijro/camoufox 135 and NO bundled Windows fonts:
	// - UA aligned to 135.0 on launch copy only (base map untouched!)
	// - fonts dropped so missing Windows fonts don't break rendering
	build135 := BuildInfo{Version: "135.0.1-beta.24", FirefoxMajor: 135, HasWindowsFonts: false}
	launch135 := buildLoginLaunchConfig(base, prof, build135, "darwin")
	if got := launch135["navigator.userAgent"].(string); !strings.Contains(got, "Firefox/135.0") || !strings.Contains(got, "rv:135.0") {
		t.Fatalf("expected launch UA aligned to 135.0, got %q", got)
	}
	if got := base["navigator.userAgent"].(string); !strings.Contains(got, "Firefox/159.0") {
		t.Fatalf("base persisted fingerprint must not be mutated, got %q", got)
	}
	if _, hasFonts := launch135["fonts"]; hasFonts {
		t.Fatalf("expected fonts key omitted on non-Windows host without Windows font bundle")
	}
	if launch135["AudioContext:sampleRate"] != 44100 || launch135["AudioContext:maxChannelCount"] != 6 {
		t.Fatalf("expected profile audio parameters preserved, got %v / %v", launch135["AudioContext:sampleRate"], launch135["AudioContext:maxChannelCount"])
	}
	if launch135["voices:blockIfNotDefined"] != true {
		t.Fatalf("expected voices:blockIfNotDefined=true")
	}

	// Prefs without Windows font pack must not force font.name-list.* overrides
	prefsNoFonts, err := buildLoginPreferences("", "", launch135, prof, build135, "darwin")
	if err != nil {
		t.Fatalf("buildLoginPreferences failed: %v", err)
	}
	if _, ok := prefsNoFonts["font.name.sans-serif.x-western"]; ok {
		t.Fatalf("expected Windows font prefs skipped when HasWindowsFonts=false")
	}
	if prefsNoFonts["layout.css.prefers-color-scheme.content-override"] != 0 {
		t.Fatalf("expected dark scheme override=0, got %v", prefsNoFonts["layout.css.prefers-color-scheme.content-override"])
	}

	// Non-Windows host WITH bundled Windows fonts keeps fonts + aliases + Windows font prefs
	build159Fonts := BuildInfo{Version: BuiltinRelease, FirefoxMajor: 159, HasWindowsFonts: true}
	launch159 := buildLoginLaunchConfig(base, prof, build159Fonts, "linux")
	if len(fontList(launch159["fonts"])) < 2 {
		t.Fatalf("expected Windows fonts retained when HasWindowsFonts=true, got %v", launch159["fonts"])
	}
	prefsWithFonts, err := buildLoginPreferences("socks5://127.0.0.1:1080", "localhost", launch159, prof, build159Fonts, "linux")
	if err != nil {
		t.Fatalf("buildLoginPreferences socks5 failed: %v", err)
	}
	if prefsWithFonts["network.proxy.socks_version"] != 5 || prefsWithFonts["network.proxy.socks_remote_dns"] != true {
		t.Fatalf("expected socks5 remote dns prefs, got %+v", prefsWithFonts)
	}

	// Cross-version properties.json filtering drops unsupported and removed keys on launch copy only
	foxDir := t.TempDir()
	foxExe := filepath.Join(foxDir, "camoufox-bin")
	if err := os.WriteFile(foxExe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	propsJSON := `[
		{"property": "navigator.userAgent", "type": "str"},
		{"property": "headers.User-Agent", "type": "str"},
		{"property": "navigator.language", "type": "str"},
		{"property": "cpu:vendor", "type": "str", "removed": "159.0-beta.35"}
	]`
	if err := os.WriteFile(filepath.Join(foxDir, "properties.json"), []byte(propsJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	baseWithExtra := map[string]any{
		"navigator.userAgent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:159.0) Gecko/20100101 Firefox/159.0",
		"headers.User-Agent":  "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:159.0) Gecko/20100101 Firefox/159.0",
		"navigator.language":  "en-US",
		"cpu:vendor":          "GenuineIntel",
		"media:spoof_codecs":  true,
	}
	filtered := buildLoginLaunchConfig(baseWithExtra, nil, BuildInfo{Path: foxExe, Version: "152.0.4-beta.29", FirefoxMajor: 152}, "linux")
	if _, ok := filtered["cpu:vendor"]; ok {
		t.Fatalf("expected removed property cpu:vendor to be filtered out")
	}
	if _, ok := filtered["media:spoof_codecs"]; ok {
		t.Fatalf("expected unsupported property media:spoof_codecs to be filtered out")
	}
	if _, ok := filtered["navigator.language"]; !ok {
		t.Fatalf("expected supported property navigator.language preserved")
	}
	if _, ok := baseWithExtra["media:spoof_codecs"]; !ok {
		t.Fatalf("base fingerprint map must not be mutated by properties filtering")
	}
}

func TestWindowsFontconfigSupportsGroupsAndLegacyLayout(t *testing.T) {
	tmp := t.TempDir()
	profile := t.TempDir()
	exe := filepath.Join(tmp, "camoufox-bin")
	_ = os.WriteFile(exe, []byte(""), 0o755)
	_ = os.MkdirAll(filepath.Join(tmp, "fontconfig", "windows"), 0o755)
	_ = os.WriteFile(filepath.Join(tmp, "fontconfig", "windows", "fonts.conf"), []byte(`<fontconfig><dir prefix="cwd">fonts</dir><const>hintfull</const></fontconfig>`), 0o644)

	// Legacy fonts/windows layout
	_ = os.MkdirAll(filepath.Join(tmp, "fonts", "windows"), 0o755)
	fcPath, err := windowsFontconfig(exe, profile)
	if err != nil {
		t.Fatalf("windowsFontconfig legacy layout failed: %v", err)
	}
	data, err := os.ReadFile(fcPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), filepath.Join(tmp, "fonts", "windows")) {
		t.Fatalf("expected legacy fonts/windows dir in generated fonts.conf, got:\n%s", string(data))
	}
	if !strings.Contains(string(data), "<const>hintslight</const>") {
		t.Fatalf("expected hintslight replacement in fonts.conf")
	}
}

func TestBiDiLoginSessionFlowAndDriveAutoConsent(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var (
		evalCalls     atomic.Int32
		driveApproved atomic.Bool
		popupOpened   atomic.Bool
		popupClosed   atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		for {
			var req struct {
				ID     int            `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if err := conn.ReadJSON(&req); err != nil {
				return
			}
			respond := func(result map[string]any) {
				_ = conn.WriteJSON(map[string]any{
					"type":   "success",
					"id":     req.ID,
					"result": result,
				})
			}

			switch req.Method {
			case "session.new", "session.subscribe", "session.end":
				respond(map[string]any{})
			case "browsingContext.getTree":
				contexts := []map[string]any{{"context": "ctx-main", "url": "https://aistudio.google.com/prompts/new_chat"}}
				if popupOpened.Load() && !popupClosed.Load() {
					contexts = append(contexts, map[string]any{"context": "ctx-popup", "url": "https://accounts.google.com/o/oauth2/v2/auth"})
				}
				respond(map[string]any{"contexts": contexts})
			case "browsingContext.navigate":
				navURL, _ := req.Params["url"].(string)
				respond(map[string]any{"navigation": "nav-1", "url": navURL})
				// Simulate GenerateAccessToken event
				status := http.StatusUnauthorized
				if driveApproved.Load() {
					status = http.StatusOK
				}
				_ = conn.WriteJSON(map[string]any{
					"type":   "event",
					"method": "network.responseCompleted",
					"params": map[string]any{
						"context": "ctx-main",
						"request": map[string]any{
							"method": http.MethodPost,
							"url":    "https://alkalimakersuite-pa.clients6.google.com" + accessTokenPath,
						},
						"response": map[string]any{"status": status},
					},
				})
			case "script.evaluate":
				target, _ := req.Params["target"].(map[string]any)
				ctxID, _ := target["context"].(string)
				expr, _ := req.Params["expression"].(string)
				if ctxID == "ctx-popup" {
					if strings.Contains(expr, "'approve'") {
						respond(map[string]any{"type": "success", "result": map[string]any{"type": "string", "value": "approve"}})
					} else {
						respond(map[string]any{"type": "success", "result": map[string]any{"type": "string", "value": "[120,240]"}})
					}
					continue
				}
				if strings.Contains(expr, "ms-auth-request-dialog") {
					respond(map[string]any{"type": "success", "result": map[string]any{"type": "string", "value": "[300,400]"}})
					continue
				}
				if expr == "0" {
					respond(map[string]any{"type": "success", "result": map[string]any{"type": "number", "value": 0}})
					continue
				}
				n := evalCalls.Add(1)
				payload := loginPageInspect{
					Href:      "https://aistudio.google.com/prompts/new_chat",
					HasPrompt: n >= 2,
					Email:     "fox.user@gmail.com",
					LocalStorage: []localStorageItem{
						{Name: "pref", Value: "1"},
					},
				}
				if n == 1 {
					payload.Href = "https://accounts.google.com/signin"
					payload.HasPrompt = false
					payload.Email = ""
				}
				raw, _ := json.Marshal(payload)
				respond(map[string]any{"type": "success", "result": map[string]any{"type": "string", "value": string(raw)}})
			case "input.performActions":
				ctxID, _ := req.Params["context"].(string)
				if ctxID == "ctx-main" {
					popupOpened.Store(true)
				} else if ctxID == "ctx-popup" {
					driveApproved.Store(true)
					popupClosed.Store(true)
				}
				respond(map[string]any{})
			case "storage.getCookies":
				respond(map[string]any{
					"cookies": []map[string]any{
						{
							"name":     "SAPISID",
							"value":    map[string]any{"type": "string", "value": "sapisid-val"},
							"domain":   ".google.com",
							"path":     "/",
							"httpOnly": false,
							"secure":   true,
							"sameSite": "none",
						},
					},
				})
			default:
				respond(map[string]any{})
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/session"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	session, err := attachLoginSession(ctx, wsURL, nil, aiStudioOrigin+"/prompts/new_chat")
	if err != nil {
		t.Fatalf("attachLoginSession failed: %v", err)
	}
	defer func() { _ = session.Close() }()

	origins := make(map[string]storageOrigin)
	inspect, err := session.waitLogin(ctx, origins)
	if err != nil {
		t.Fatalf("waitLogin failed: %v", err)
	}
	if inspect.Email != "fox.user@gmail.com" {
		t.Fatalf("expected fox.user@gmail.com, got %q", inspect.Email)
	}
	if err := session.authorizeDrive(ctx, inspect.Email, inspect.AccessTokenStatus); err != nil {
		t.Fatalf("authorizeDrive failed: %v", err)
	}
	if !driveApproved.Load() {
		t.Fatalf("expected Drive OAuth consent to be approved")
	}
	state, err := session.exportStorageState(ctx, origins)
	if err != nil {
		t.Fatalf("exportStorageState failed: %v", err)
	}
	if len(state.Cookies) != 1 || state.Cookies[0].Name != "SAPISID" || state.Cookies[0].SameSite != "None" {
		t.Fatalf("unexpected exported cookies: %+v", state.Cookies)
	}
	if len(state.Origins) != 2 {
		t.Fatalf("expected 2 Google origins captured (accounts + aistudio), got %+v", state.Origins)
	}
}

func TestBiDiVerifyInjectsCookiesAndPollsUntilVerified(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var (
		setCookieCount atomic.Int32
		preloadCount   atomic.Int32
		hrefCalls      atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			var req struct {
				ID     int            `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if err := conn.ReadJSON(&req); err != nil {
				return
			}
			respond := func(result map[string]any) {
				_ = conn.WriteJSON(map[string]any{"type": "success", "id": req.ID, "result": result})
			}
			switch req.Method {
			case "session.new", "session.subscribe", "session.end":
				respond(map[string]any{})
			case "browsingContext.getTree":
				respond(map[string]any{"contexts": []map[string]any{{"context": "ctx-verify", "url": "about:blank"}}})
			case "storage.setCookie":
				setCookieCount.Add(1)
				respond(map[string]any{})
			case "script.addPreloadScript":
				preloadCount.Add(1)
				respond(map[string]any{"script": "preload-1"})
			case "browsingContext.navigate":
				respond(map[string]any{"navigation": "nav-v"})
			case "script.evaluate":
				expr, _ := req.Params["expression"].(string)
				if expr == "location.href" {
					n := hrefCalls.Add(1)
					pageURL := "https://aistudio.google.com/verify-account"
					if n >= 2 {
						pageURL = "https://aistudio.google.com/prompts/new_chat"
					}
					respond(map[string]any{"type": "success", "result": map[string]any{"type": "string", "value": pageURL}})
					continue
				}
				respond(map[string]any{"type": "success", "result": map[string]any{"type": "string", "value": `[{"name":"k","value":"v"}]`}})
			case "storage.getCookies":
				respond(map[string]any{
					"cookies": []map[string]any{
						{
							"name":     "SAPISID",
							"value":    map[string]any{"type": "string", "value": "rotated-sapisid"},
							"domain":   ".google.com",
							"path":     "/",
							"httpOnly": false,
							"secure":   true,
							"sameSite": "none",
						},
					},
				})
			default:
				respond(map[string]any{})
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/session"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	initial := storageState{
		Cookies: []storageCookie{{
			Name:     "SAPISID",
			Value:    "orig-sapisid",
			Domain:   ".google.com",
			Path:     "/",
			Secure:   true,
			SameSite: "None",
		}},
		Origins: []storageOrigin{{
			Origin:       "https://aistudio.google.com",
			LocalStorage: []localStorageItem{{Name: "theme", Value: "dark"}},
		}},
	}
	session, err := attachLoginSessionWithState(ctx, wsURL, nil, initial, VerificationURLForAuthUser(0))
	if err != nil {
		t.Fatalf("attachLoginSessionWithState failed: %v", err)
	}
	defer func() { _ = session.Close() }()

	if setCookieCount.Load() != 1 || preloadCount.Load() != 1 {
		t.Fatalf("expected 1 cookie and 1 localStorage preload injected, got cookies=%d preloads=%d", setCookieCount.Load(), preloadCount.Load())
	}

	var steps []string
	var checkedLatest []byte
	origins := map[string]storageOrigin{"https://aistudio.google.com": initial.Origins[0]}
	pending, latest, err := session.waitVerification(ctx, origins, func(_ context.Context, raw []byte) (bool, error) {
		checkedLatest = append([]byte(nil), raw...)
		return false, nil
	}, func(step string) {
		steps = append(steps, step)
	}, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("waitVerification failed: %v", err)
	}
	if pending {
		t.Fatalf("expected verification to complete (pending=false)")
	}
	if !strings.Contains(string(checkedLatest), "rotated-sapisid") || !strings.Contains(string(latest), "rotated-sapisid") {
		t.Fatalf("expected updated cookies passed to verification callback, got %s", string(checkedLatest))
	}
	if len(steps) < 2 || steps[0] != "verify" || steps[1] != "verifying" {
		t.Fatalf("unexpected verify steps: %v", steps)
	}
}

func TestBrowserProxyRelaysUnauthenticatedHTTPSProxy(t *testing.T) {
	relay, proxyURL, err := browserProxy("https://proxy.example.com:8443")
	if err != nil {
		t.Fatalf("browserProxy(https): %v", err)
	}
	if relay == nil {
		t.Fatalf("expected local SOCKS5 relay for unauthenticated https:// proxy")
	}
	defer func() { _ = relay.Close() }()
	if !strings.HasPrefix(proxyURL, "socks5://127.0.0.1:") {
		t.Fatalf("expected local socks5 relay URL, got %q", proxyURL)
	}

	plainRelay, plainURL, err := browserProxy("http://127.0.0.1:7890")
	if err != nil || plainRelay != nil || plainURL != "http://127.0.0.1:7890" {
		t.Fatalf("expected plain http proxy passthrough, got relay=%v url=%q err=%v", plainRelay != nil, plainURL, err)
	}
	socksRelay, socksURL, err := browserProxy("socks5h://127.0.0.1:1080")
	if err != nil || socksRelay != nil || socksURL != "socks5h://127.0.0.1:1080" {
		t.Fatalf("expected plain socks5h proxy passthrough, got relay=%v url=%q err=%v", socksRelay != nil, socksURL, err)
	}
}

func TestLoginStartURLAndInstallCookiesSkipsExpiredAndBadCookies(t *testing.T) {
	if got := loginStartURL("user@gmail.com", 0, true, true); got != "https://aistudio.google.com/prompts/new_chat" {
		t.Fatalf("unexpected startURL with cookies: %q", got)
	}
	if got := loginStartURL("user@gmail.com", 2, true, true); got != "https://aistudio.google.com/u/2/prompts/new_chat" {
		t.Fatalf("unexpected startURL with authUser=2: %q", got)
	}
	if got := loginStartURL("user@gmail.com", 0, true, false); !strings.Contains(got, "accounts.google.com/ServiceLogin") || !strings.Contains(got, "Email=user%40gmail.com") {
		t.Fatalf("expected ServiceLogin with Email hint when reusing session without cookies, got %q", got)
	}
	if got := loginStartURL("user@gmail.com", 0, false, false); got != "https://aistudio.google.com/prompts/new_chat" {
		t.Fatalf("fresh login must navigate straight to new_chat, got %q", got)
	}

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var attempted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			var req struct {
				ID     int            `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if err := conn.ReadJSON(&req); err != nil {
				return
			}
			switch req.Method {
			case "session.new", "session.subscribe", "session.end", "browsingContext.navigate":
				_ = conn.WriteJSON(map[string]any{"type": "success", "id": req.ID, "result": map[string]any{}})
			case "browsingContext.getTree":
				_ = conn.WriteJSON(map[string]any{"type": "success", "id": req.ID, "result": map[string]any{
					"contexts": []map[string]any{{"context": "ctx-relogin", "url": "about:blank"}},
				}})
			case "storage.setCookie":
				cookie, _ := req.Params["cookie"].(map[string]any)
				name, _ := cookie["name"].(string)
				attempted = append(attempted, name)
				if name == "BAD_COOKIE" {
					_ = conn.WriteJSON(map[string]any{"type": "error", "id": req.ID, "error": "invalid argument", "message": "bad cookie"})
					continue
				}
				_ = conn.WriteJSON(map[string]any{"type": "success", "id": req.ID, "result": map[string]any{}})
			default:
				_ = conn.WriteJSON(map[string]any{"type": "success", "id": req.ID, "result": map[string]any{}})
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/session"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	initial := storageState{
		Cookies: []storageCookie{
			{Name: "EXPIRED", Value: "old", Domain: ".google.com", Path: "/", Expires: 1000},
			{Name: "BAD_COOKIE", Value: "bad", Domain: ".google.com", Path: "/", Expires: -1},
			{Name: "ACCOUNT_CHOOSER", Value: "ok", Domain: "accounts.google.com", Path: "/", Expires: -1, Secure: true},
		},
	}
	session, err := attachLoginSessionWithState(ctx, wsURL, nil, initial, NewChatURLForAuthUser(0))
	if err != nil {
		t.Fatalf("attachLoginSessionWithState must tolerate expired and single rejected cookie: %v", err)
	}
	_ = session.Close()
	if strings.Contains(strings.Join(attempted, ","), "EXPIRED") {
		t.Fatalf("expired cookie should have been skipped, attempted=%v", attempted)
	}
	if !strings.Contains(strings.Join(attempted, ","), "ACCOUNT_CHOOSER") {
		t.Fatalf("valid cookie after rejected cookie must still be installed, attempted=%v", attempted)
	}
}
