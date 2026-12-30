package camoufoxnative

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// ErrNoDisplay 表示当前无图形界面，无法启动交互式桌面浏览器窗口
var ErrNoDisplay = errors.New("当前环境没有图形界面（缺少 DISPLAY / WAYLAND_DISPLAY），无法打开 Camoufox 登录窗口")

// LoginOptions 配置本地隔离 Camoufox 登录环境；
// ReuseSession 为真且传入 StorageStateJSON 时会预先恢复已有账户 Cookie / localStorage 复用登录态
type LoginOptions struct {
	ExecutablePath   string
	Build            BuildInfo
	Directory        string
	Email            string
	AuthUser         int
	StorageStateJSON []byte
	ReuseSession     bool
	Locale           string
	Timezone         string
	Proxy            string
	ProxyBypass      string
	Timeout          time.Duration
	Log              io.Writer
}

// LoginResult 记录隔离 Camoufox 导出的认证状态与元数据
type LoginResult struct {
	StorageStateJSON []byte
	Email            string
	PageURL          string
	VerifiedAt       time.Time
	DriveError       string
	CloseError       string
	CamoufoxVersion  string
}

// VerifyOptions 定义在同指纹隔离 Camoufox 中加载已有账户 Cookie 并打开官网验证页的环境与核对回调
type VerifyOptions struct {
	ExecutablePath    string
	Build             BuildInfo
	Directory         string
	StorageStateJSON  []byte
	AuthUser          int
	Locale            string
	Timezone          string
	Proxy             string
	ProxyBypass       string
	Timeout           time.Duration
	Log               io.Writer
	CheckVerification func(context.Context, []byte) (bool, error)
	OnVerifyStep      func(string)
	PollInterval      time.Duration
}

const defaultVerifyPollInterval = 10 * time.Second

type storageState struct {
	Cookies []storageCookie `json:"cookies"`
	Origins []storageOrigin `json:"origins,omitempty"`
}

type storageCookie struct {
	Name         string  `json:"name"`
	Value        string  `json:"value"`
	Domain       string  `json:"domain"`
	Path         string  `json:"path"`
	Expires      float64 `json:"expires"`
	HTTPOnly     bool    `json:"httpOnly"`
	Secure       bool    `json:"secure"`
	SameSite     string  `json:"sameSite,omitempty"`
	PartitionKey string  `json:"partitionKey,omitempty"`
}

type storageOrigin struct {
	Origin       string             `json:"origin"`
	LocalStorage []localStorageItem `json:"localStorage,omitempty"`
}

type localStorageItem struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type loginSession struct {
	process    *browserProcess
	connection *websocket.Conn
	client     *bidiClient
	contextID  string
}

type loginPageInspect struct {
	Href              string             `json:"href"`
	HasPrompt         bool               `json:"hasPrompt"`
	HasDialog         bool               `json:"hasDialog"`
	Email             string             `json:"email"`
	AccessTokenStatus int                `json:"accessTokenStatus"`
	LocalStorage      []localStorageItem `json:"ls"`
}

// loginInspectExpression 一次评估同时完成安全引导关闭、输入框与阻断弹窗判定、WIZ/DOM 邮箱提取与 localStorage 采样
const loginInspectExpression = `(() => {
  const visible = el => {
    if (!el) return false;
    try {
      if (typeof el.checkVisibility === 'function') {
        return el.checkVisibility({visibilityProperty: true});
      }
    } catch {}
    const rect = el.getBoundingClientRect();
    return rect.width > 0 && rect.height > 0;
  };
  const buttonEnabled = btn => btn && !btn.matches(':disabled') && !btn.closest('[aria-disabled="true"]');
  const dismissSelectors = [
    'ms-g1-welcome-dialog button[aria-label="Close dialog"]',
    'button[aria-label="Close guided tour"]',
    '#glue-cookie-notification-bar-1 .glue-cookie-notification-bar__reject'
  ];
  for (const sel of dismissSelectors) {
    try {
      const btn = [...document.querySelectorAll(sel)].find(visible);
      if (btn && buttonEnabled(btn)) btn.click();
    } catch {}
  }

  let email = '';
  try {
    const wiz = window.WIZ_global_data && window.WIZ_global_data.oPEP7c;
    if (typeof wiz === 'string' && wiz.includes('@')) email = wiz.trim();
  } catch {}
  if (!email) {
    const values = [document.body?.innerText || ''];
    for (const el of document.querySelectorAll('[aria-label],[data-email]')) {
      values.push(el.getAttribute('aria-label') || '');
      values.push(el.getAttribute('data-email') || '');
    }
    email = values.join('\n').match(/[A-Z0-9._%+-]+@[A-Z0-9.-]+\.[A-Z]{2,}/i)?.[0] || '';
  }

  let ls = [];
  try {
    ls = Object.keys(localStorage).sort().map(name => ({name, value: localStorage.getItem(name) || ''}));
  } catch {}

  const promptBox = [...document.querySelectorAll('ms-prompt-box textarea')].find(visible) || null;
  const blockingDialogs = [...document.querySelectorAll('mat-dialog-container, ms-tos-dialog, ms-onboarding')].filter(visible);
  const hasPrompt = Boolean(promptBox) && blockingDialogs.length === 0;
  const hasDialog = blockingDialogs.length > 0;

  let accessTokenStatus = 0;
  try {
    const entries = performance.getEntriesByType('resource').filter(e => e.name && e.name.endsWith('/GenerateAccessToken'));
    if (entries.length > 0) {
      const last = entries[entries.length - 1];
      if (typeof last.responseStatus === 'number' && last.responseStatus > 0) {
        accessTokenStatus = last.responseStatus;
      }
    }
  } catch {}

  return JSON.stringify({
    href: location.href || '',
    hasPrompt,
    hasDialog,
    email: (email || '').toLowerCase().trim(),
    accessTokenStatus,
    ls
  });
})()`

// Login 启动本机隔离 Camoufox（按账户生成并加载独立 camoufox-fingerprint.json + 临时 profile），
// 等待用户完成 Google Sign-In 并进入 AI Studio 后，自动处理 Drive 授权并导出 storage state
func Login(ctx context.Context, options LoginOptions) (result LoginResult, err error) {
	if !HasDisplay() {
		return LoginResult{}, ErrNoDisplay
	}
	timeout := options.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	loginCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	build := options.Build
	if build.Path == "" {
		inspected, inspectErr := InspectBuild(options.ExecutablePath)
		if inspectErr != nil {
			return LoginResult{}, &LaunchError{Err: inspectErr}
		}
		build = inspected
	}
	options.ExecutablePath = build.Path

	var initialState storageState
	if options.ReuseSession && len(options.StorageStateJSON) > 0 {
		_ = json.Unmarshal(options.StorageStateJSON, &initialState)
	}
	startURL := loginStartURL(options.Email, options.AuthUser, options.ReuseSession, len(initialState.Cookies) > 0)

	session, err := startLoginSession(loginCtx, options, build, initialState, startURL)
	if err != nil {
		if exited := loginBrowserExit(err); exited != nil {
			return LoginResult{}, &LaunchError{Err: exited}
		}
		return LoginResult{}, err
	}
	defer func() {
		closeErr := session.Close()
		if exited := loginBrowserExit(err); exited != nil {
			err = errors.Join(exited, closeErr)
			return
		}
		if err == nil && closeErr != nil {
			result.CloseError = closeErr.Error()
			return
		}
		err = errors.Join(err, closeErr)
	}()

	origins := make(map[string]storageOrigin, len(initialState.Origins))
	for _, origin := range initialState.Origins {
		if origin.Origin != "" {
			origins[origin.Origin] = origin
		}
	}
	inspect, err := session.waitLogin(loginCtx, origins)
	if err != nil {
		return LoginResult{}, err
	}

	email := strings.ToLower(strings.TrimSpace(inspect.Email))
	driveErr := session.authorizeDriveForAuthUser(loginCtx, email, inspect.AccessTokenStatus, options.AuthUser)
	if err := loginCtx.Err(); err != nil {
		return LoginResult{}, err
	}

	// Drive 授权返回后补采一次页面邮箱与当前 origin localStorage
	if afterInspect, inspectErr := session.inspectPage(loginCtx); inspectErr == nil {
		recordOriginStorage(afterInspect.Href, afterInspect.LocalStorage, origins)
		if email == "" && afterInspect.Email != "" {
			email = strings.ToLower(strings.TrimSpace(afterInspect.Email))
		}
	}

	state, err := session.exportStorageState(loginCtx, origins)
	if err != nil {
		return LoginResult{}, err
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return LoginResult{}, fmt.Errorf("编码 storage state: %w", err)
	}
	result = LoginResult{
		StorageStateJSON: encoded,
		Email:            email,
		PageURL:          inspect.Href,
		VerifiedAt:       time.Now().UTC(),
		DriveError:       errorText(driveErr),
		CamoufoxVersion:  build.Version,
	}
	return result, nil
}

// Verify 使用同一份持久化账户指纹启动隔离 Camoufox，预先注入该账户的 Cookie 与 localStorage，
// 直接打开官网验证页（verify-account）并监听页面跳转与定时核对，直至验证通过或用户关闭窗口；
// 返回结束时账户是否仍需要验证
func Verify(ctx context.Context, options VerifyOptions) (bool, error) {
	if !HasDisplay() {
		return true, ErrNoDisplay
	}
	var state storageState
	if err := json.Unmarshal(options.StorageStateJSON, &state); err != nil {
		return true, fmt.Errorf("解析账户 storage state: %w", err)
	}
	if len(state.Cookies) == 0 {
		return true, errors.New("账户没有可用于验证的 Cookie")
	}
	timeout := options.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	verifyCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	build := options.Build
	if build.Path == "" {
		inspected, inspectErr := InspectBuild(options.ExecutablePath)
		if inspectErr != nil {
			return true, &LaunchError{Err: inspectErr}
		}
		build = inspected
	}
	loginOpts := LoginOptions{
		ExecutablePath: build.Path,
		Build:          build,
		Directory:      options.Directory,
		Locale:         options.Locale,
		Timezone:       options.Timezone,
		Proxy:          options.Proxy,
		ProxyBypass:    options.ProxyBypass,
		Timeout:        timeout,
		Log:            options.Log,
	}
	session, err := startLoginSession(verifyCtx, loginOpts, build, state, VerificationURLForAuthUser(options.AuthUser))
	if err != nil {
		if exited := loginBrowserExit(err); exited != nil {
			return true, &LaunchError{Err: exited}
		}
		return true, err
	}
	defer func() { _ = session.Close() }()

	origins := make(map[string]storageOrigin, len(state.Origins))
	for _, origin := range state.Origins {
		if origin.Origin != "" {
			origins[origin.Origin] = origin
		}
	}
	pending, _, verifyErr := session.waitVerification(verifyCtx, origins, options.CheckVerification, options.OnVerifyStep, options.PollInterval)
	if verifyErr != nil && (loginBrowserExit(verifyErr) != nil || verifyCtx.Err() != nil) {
		return true, nil
	}
	return pending, verifyErr
}

// NewChatURLForAuthUser 返回按会话 authUser 构造的 AI Studio 新建对话页地址
func NewChatURLForAuthUser(authUser int) string {
	if authUser > 0 {
		return fmt.Sprintf("%s/u/%d/prompts/new_chat", aiStudioOrigin, authUser)
	}
	return aiStudioOrigin + "/prompts/new_chat"
}

// LibraryURLForAuthUser 返回按会话 authUser 构造的 AI Studio Library 页地址
func LibraryURLForAuthUser(authUser int) string {
	if authUser > 0 {
		return fmt.Sprintf("%s/u/%d/library", aiStudioOrigin, authUser)
	}
	return aiStudioOrigin + "/library"
}

func loginStartURL(email string, authUser int, reuseSession bool, hasCookies bool) string {
	target := NewChatURLForAuthUser(authUser)
	email = strings.TrimSpace(email)
	if reuseSession && !hasCookies && strings.Contains(email, "@") {
		encodedTarget := url.QueryEscape(target)
		return "https://accounts.google.com/ServiceLogin?continue=" + encodedTarget +
			"&followup=" + encodedTarget +
			"&ltmpl=aistudio&Email=" + url.QueryEscape(email)
	}
	return target
}

// VerificationURLForAuthUser 返回按会话 authUser 构造的 AI Studio 验证页地址
func VerificationURLForAuthUser(authUser int) string {
	if authUser > 0 {
		return fmt.Sprintf("%s/u/%d/verify-account", aiStudioOrigin, authUser)
	}
	return AccountVerificationURL
}

func isVerificationPageURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(parsed.Hostname(), "aistudio.google.com") {
		return false
	}
	cleanPath := strings.TrimSuffix(parsed.Path, "/")
	return cleanPath == "/verify-account" || strings.HasSuffix(cleanPath, "/verify-account")
}

func isAIStudioAppURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(parsed.Hostname(), "aistudio.google.com") {
		return false
	}
	return !isVerificationPageURL(raw)
}

func reportVerifyStep(report func(string), step string) {
	if report != nil {
		report(step)
	}
}

func (session *loginSession) waitVerification(
	ctx context.Context,
	origins map[string]storageOrigin,
	check func(context.Context, []byte) (bool, error),
	onStep func(string),
	pollInterval time.Duration,
) (bool, []byte, error) {
	if pollInterval <= 0 {
		pollInterval = defaultVerifyPollInterval
	}
	reportVerifyStep(onStep, "verify")
	var latest []byte
	sawVerifyPage := false
	checkedAppPage := false
	lastCheck := time.Now()
	for {
		if ctx.Err() != nil {
			return true, latest, nil
		}
		pageURL, evalErr := session.client.evaluateString(ctx, session.contextID, "location.href")
		if evalErr != nil {
			if loginBrowserExit(evalErr) != nil || ctx.Err() != nil {
				return true, latest, nil
			}
			if !retryablePageEvaluation(evalErr) {
				return true, latest, fmt.Errorf("读取账户验证页面: %w", evalErr)
			}
			if waitContext(ctx, 300*time.Millisecond) != nil {
				return true, latest, nil
			}
			continue
		}
		session.captureCurrentOriginStorage(ctx, pageURL, origins)
		if isVerificationPageURL(pageURL) {
			sawVerifyPage = true
			checkedAppPage = false
		}
		leftVerify := isAIStudioAppURL(pageURL) && (sawVerifyPage || !checkedAppPage)
		due := time.Since(lastCheck) >= pollInterval
		if check != nil && (leftVerify || due) {
			if exported, exportErr := session.exportStorageState(ctx, origins); exportErr == nil {
				if raw, marshalErr := json.Marshal(exported); marshalErr == nil {
					latest = raw
				}
			} else if loginBrowserExit(exportErr) != nil || ctx.Err() != nil {
				return true, latest, nil
			}
			reportVerifyStep(onStep, "verifying")
			needVerify, checkErr := check(ctx, latest)
			lastCheck = time.Now()
			if checkErr == nil && !needVerify {
				return false, latest, nil
			}
			if ctx.Err() != nil {
				return true, latest, nil
			}
			if leftVerify {
				sawVerifyPage = false
				checkedAppPage = true
			}
			reportVerifyStep(onStep, "verify")
		}
		if waitContext(ctx, 300*time.Millisecond) != nil {
			return true, latest, nil
		}
	}
}

func (session *loginSession) captureCurrentOriginStorage(ctx context.Context, pageURL string, origins map[string]storageOrigin) {
	parsed, err := url.Parse(pageURL)
	if err != nil || parsed.Scheme != "https" || !isGoogleHost(parsed.Hostname()) {
		return
	}
	raw, err := session.client.evaluateString(ctx, session.contextID, `(() => {
  try {
    return JSON.stringify(Object.keys(localStorage).sort().map(name => ({name, value: localStorage.getItem(name) || ''})));
  } catch {
    return '[]';
  }
})()`)
	if err != nil || strings.TrimSpace(raw) == "" {
		return
	}
	var items []localStorageItem
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return
	}
	origin := parsed.Scheme + "://" + parsed.Host
	origins[origin] = storageOrigin{Origin: origin, LocalStorage: items}
}

func startLoginSession(ctx context.Context, options LoginOptions, build BuildInfo, state storageState, startURL string) (*loginSession, error) {
	if startURL == "" {
		startURL = aiStudioOrigin + "/prompts/new_chat"
	}
	fingerprintPath := filepath.Join(options.Directory, "storage-state.json")
	fingerprint, err := loadAccountCamoufoxConfig(fingerprintPath, camoufoxFirefoxMajor, options.Locale, options.Timezone)
	if err != nil {
		return nil, &LaunchError{Err: err}
	}
	var profPtr *AccountProfile
	if prof, profErr := loadAccountProfile(fingerprintPath); profErr == nil {
		profPtr = &prof
	}

	process, endpoint, err := launchLoginBrowser(ctx, Options{
		ExecutablePath: options.ExecutablePath,
		Locale:         options.Locale,
		Timezone:       options.Timezone,
		Proxy:          options.Proxy,
		ProxyBypass:    options.ProxyBypass,
		Headless:       false,
		ReadyTimeout:   45 * time.Second,
		Log:            options.Log,
	}, fingerprint, profPtr, build)
	if err != nil {
		return nil, err
	}

	session, err := attachLoginSessionWithState(ctx, endpoint, process, state, startURL)
	if err != nil {
		_ = process.Close()
		var launchErr *LaunchError
		if !errors.As(err, &launchErr) && ctx.Err() == nil {
			return nil, &LaunchError{Err: err}
		}
		return nil, err
	}
	return session, nil
}

// attachLoginSession 连接到已监听 WebDriver BiDi 的端点，初始化会话、订阅事件并导航到目标页
func attachLoginSession(ctx context.Context, endpoint string, process *browserProcess, startURL string) (*loginSession, error) {
	return attachLoginSessionWithState(ctx, endpoint, process, storageState{}, startURL)
}

func attachLoginSessionWithState(ctx context.Context, endpoint string, process *browserProcess, state storageState, startURL string) (*loginSession, error) {
	session := &loginSession{process: process}
	failed := true
	defer func() {
		if failed {
			if session.connection != nil {
				_ = session.connection.Close()
			}
		}
	}()

	dialer := websocket.Dialer{HandshakeTimeout: 30 * time.Second}
	connection, _, err := dialer.DialContext(ctx, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("连接 Camoufox BiDi: %w", err)
	}
	session.connection = connection
	session.client = newBiDiClient(connection, process)

	if _, err := session.client.command(ctx, "session.new", map[string]any{"capabilities": map[string]any{}}); err != nil {
		return nil, err
	}
	tree, err := session.client.command(ctx, "browsingContext.getTree", map[string]any{"maxDepth": 0})
	if err != nil {
		return nil, err
	}
	contexts, _ := tree["contexts"].([]any)
	if len(contexts) == 0 {
		return nil, errors.New("Camoufox BiDi 未返回初始 tab")
	}
	root, _ := contexts[0].(map[string]any)
	session.contextID, _ = root["context"].(string)
	if session.contextID == "" {
		return nil, errors.New("Camoufox BiDi 初始 tab 无效")
	}
	if len(state.Origins) != 0 {
		if err := session.client.installLocalStorage(ctx, session.contextID, state.Origins); err != nil {
			return nil, err
		}
	}
	if len(state.Cookies) != 0 {
		if err := session.client.installCookies(ctx, state.Cookies); err != nil {
			return nil, err
		}
	}
	if _, err := session.client.command(ctx, "session.subscribe", map[string]any{
		"events":   []string{"network.responseCompleted", "browsingContext.navigationStarted"},
		"contexts": []string{session.contextID},
	}); err != nil {
		return nil, err
	}
	if _, err := session.client.command(ctx, "browsingContext.navigate", map[string]any{
		"context": session.contextID,
		"url":     startURL,
		"wait":    "interactive",
	}); err != nil && !commandErrorContains(err, "NS_ERROR_ABORT") {
		return nil, fmt.Errorf("导航 AI Studio: %w", err)
	}
	failed = false
	return session, nil
}

func (session *loginSession) inspectPage(ctx context.Context) (loginPageInspect, error) {
	raw, err := session.client.evaluateString(ctx, session.contextID, loginInspectExpression)
	if err != nil {
		return loginPageInspect{}, err
	}
	if strings.TrimSpace(raw) == "" {
		return loginPageInspect{}, errors.New("页面检查返回空结果")
	}
	var inspect loginPageInspect
	if err := json.Unmarshal([]byte(raw), &inspect); err != nil {
		return loginPageInspect{}, fmt.Errorf("解析登录页状态: %w", err)
	}
	return inspect, nil
}

func (session *loginSession) waitLogin(ctx context.Context, origins map[string]storageOrigin) (loginPageInspect, error) {
	for {
		if err := ctx.Err(); err != nil {
			return loginPageInspect{}, err
		}
		inspect, err := session.inspectPage(ctx)
		if err != nil {
			if !retryablePageEvaluation(err) {
				return loginPageInspect{}, fmt.Errorf("读取隔离登录页面: %w", err)
			}
			if waitErr := waitContext(ctx, 300*time.Millisecond); waitErr != nil {
				return loginPageInspect{}, waitErr
			}
			continue
		}
		recordOriginStorage(inspect.Href, inspect.LocalStorage, origins)
		if inspect.HasPrompt && strings.HasPrefix(inspect.Href, aiStudioOrigin+"/") {
			return inspect, nil
		}
		if waitErr := waitContext(ctx, 350*time.Millisecond); waitErr != nil {
			return loginPageInspect{}, waitErr
		}
	}
}

func recordOriginStorage(pageURL string, items []localStorageItem, origins map[string]storageOrigin) {
	parsed, err := url.Parse(pageURL)
	if err != nil || parsed.Scheme != "https" || !isGoogleHost(parsed.Hostname()) {
		return
	}
	origin := parsed.Scheme + "://" + parsed.Host
	origins[origin] = storageOrigin{Origin: origin, LocalStorage: items}
}

func (session *loginSession) exportStorageState(ctx context.Context, origins map[string]storageOrigin) (storageState, error) {
	result, err := session.client.command(ctx, "storage.getCookies", map[string]any{})
	if err != nil {
		return storageState{}, fmt.Errorf("导出 Cookie: %w", err)
	}
	items, _ := result["cookies"].([]any)
	cookies := make([]storageCookie, 0, len(items))
	for _, raw := range items {
		value, _ := raw.(map[string]any)
		cookie, ok := decodeStorageCookie(value)
		if ok {
			cookies = append(cookies, cookie)
		}
	}
	if len(cookies) == 0 {
		return storageState{}, errors.New("隔离浏览器没有可导出的 Cookie")
	}
	sort.SliceStable(cookies, func(left, right int) bool {
		if cookies[left].Domain != cookies[right].Domain {
			return cookies[left].Domain < cookies[right].Domain
		}
		if cookies[left].Name != cookies[right].Name {
			return cookies[left].Name < cookies[right].Name
		}
		return cookies[left].Path < cookies[right].Path
	})
	storageOrigins := make([]storageOrigin, 0, len(origins))
	for _, origin := range origins {
		storageOrigins = append(storageOrigins, origin)
	}
	sort.Slice(storageOrigins, func(left, right int) bool {
		return storageOrigins[left].Origin < storageOrigins[right].Origin
	})
	return storageState{Cookies: cookies, Origins: storageOrigins}, nil
}

func decodeStorageCookie(value map[string]any) (storageCookie, bool) {
	name, _ := value["name"].(string)
	domain, _ := value["domain"].(string)
	path, _ := value["path"].(string)
	if name == "" || domain == "" || path == "" {
		return storageCookie{}, false
	}
	expires := float64(-1)
	if value["expiry"] != nil {
		if parsed, ok := number(value["expiry"]); ok {
			expires = parsed
		}
	}
	sameSite, _ := value["sameSite"].(string)
	sameSite = strings.ToLower(strings.TrimSpace(sameSite))
	if sameSite != "none" && sameSite != "lax" && sameSite != "strict" {
		sameSite = ""
	} else {
		sameSite = strings.ToUpper(sameSite[:1]) + sameSite[1:]
	}
	partitionKey := decodeBiDiPartitionKey(value["partitionKey"])
	httpOnly, _ := value["httpOnly"].(bool)
	secure, _ := value["secure"].(bool)
	return storageCookie{
		Name:         name,
		Value:        remoteBytesValue(value["value"]),
		Domain:       domain,
		Path:         path,
		Expires:      expires,
		HTTPOnly:     httpOnly,
		Secure:       secure,
		SameSite:     sameSite,
		PartitionKey: partitionKey,
	}, true
}

func decodeBiDiPartitionKey(raw any) string {
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		for _, key := range []string{"sourceOrigin", "topLevelSite", "userContext"} {
			if s, ok := v[key].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		if len(v) > 0 {
			if encoded, err := json.Marshal(v); err == nil {
				return string(encoded)
			}
		}
	}
	return ""
}

func (session *loginSession) Close() error {
	if session == nil {
		return nil
	}
	if session.client != nil && session.connection != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, _ = session.client.command(closeCtx, "session.end", map[string]any{})
		cancel()
		_ = session.connection.Close()
	}
	if session.process == nil {
		return nil
	}
	return session.process.Close()
}

func loginBrowserExit(err error) error {
	if err == nil {
		return nil
	}
	if commandErrorContains(err, "Browsing context got discarded") {
		return errors.New("登录窗口已关闭，登录没有完成")
	}
	var exited *browserExited
	if !errors.As(err, &exited) {
		return nil
	}
	if exited.clean {
		return errors.New("登录窗口已关闭，登录没有完成")
	}
	return fmt.Errorf("登录浏览器意外退出: %w", err)
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func isGoogleHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	return host == "google.com" || strings.HasSuffix(host, ".google.com")
}
