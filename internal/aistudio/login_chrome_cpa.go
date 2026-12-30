package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/proxydial"
	"github.com/gorilla/websocket"
)

const (
	aiStudioBasePrefix = "https://aistudio.google.com/"
	aiStudioOriginURL  = "https://aistudio.google.com"
)

var wizEmailPattern = regexp.MustCompile(`"oPEP7c":("(?:[^"\\]|\\.)*")`)

const pageInspectExpression = `(() => {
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

  const ready = document.readyState === 'complete' || document.readyState === 'interactive';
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

  let accessTokenStatus = Number(window.__aistudio_access_token_status || 0);
  if (!accessTokenStatus) {
    try {
      const entries = performance.getEntriesByType('resource').filter(e => e.name && e.name.endsWith('/GenerateAccessToken'));
      if (entries.length > 0) {
        const last = entries[entries.length - 1];
        if (typeof last.responseStatus === 'number' && last.responseStatus > 0) {
          accessTokenStatus = last.responseStatus;
        }
      }
    } catch {}
  }

  return JSON.stringify({
    ready,
    email: (email || '').toLowerCase().trim(),
    hasPrompt,
    hasDialog,
    accessTokenStatus,
    ls,
    href: location.href || ''
  });
})()`

// NativeLoginDriver 通过启动本机 Chrome/Edge/Brave 的独立隔离窗口（临时 --user-data-dir）完成 AI Studio 登录并自动拉取凭证
type NativeLoginDriver struct {
	chromePath string
	timeout    time.Duration
}

var _ IsolatedLoginDriver = (*NativeLoginDriver)(nil)
var _ AccountVerifyDriver = (*NativeLoginDriver)(nil)

func prepareChromeProxyArg(raw string) (string, func(), error) {
	proxy := strings.TrimSpace(raw)
	if proxy == "" {
		return "", nil, nil
	}
	parsedProxy, err := url.Parse(proxy)
	if err != nil {
		return "", nil, err
	}
	if parsedProxy.User != nil {
		relay, relayErr := proxydial.StartRelay(parsedProxy)
		if relayErr != nil {
			return "", nil, relayErr
		}
		return "socks5://" + relay.Addr().String(), func() { _ = relay.Close() }, nil
	}
	if strings.EqualFold(parsedProxy.Scheme, "socks5h") {
		// Chromium --proxy-server 仅识别 socks5://（默认即远端 DNS），传入 socks5h:// 会报 ERR_NO_SUPPORTED_PROXIES。
		parsedProxy.Scheme = "socks5"
		return parsedProxy.String(), nil, nil
	}
	return proxy, nil, nil
}

func NewNativeLoginDriver(browserPath string, timeout time.Duration) (*NativeLoginDriver, error) {
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	return &NativeLoginDriver{chromePath: strings.TrimSpace(browserPath), timeout: timeout}, nil
}

// FindLocalChromeBinary 查找本机已安装的 Chrome / Chromium / Edge / Brave 可执行文件
func FindLocalChromeBinary() (string, error) {
	for _, envKey := range []string{"AISTUDIO2API_CHROME_PATH", "CHROME_PATH", "BROWSER_PATH"} {
		if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
			if info, err := os.Stat(v); err == nil && !info.IsDir() {
				return v, nil
			}
		}
	}

	var candidates []string
	home, _ := os.UserHomeDir()

	switch runtime.GOOS {
	case "darwin":
		appRelPaths := []string{
			"Google Chrome.app/Contents/MacOS/Google Chrome",
			"Google Chrome Canary.app/Contents/MacOS/Google Chrome Canary",
			"Chromium.app/Contents/MacOS/Chromium",
			"Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"Brave Browser.app/Contents/MacOS/Brave Browser",
		}
		for _, rel := range appRelPaths {
			candidates = append(candidates, filepath.Join("/Applications", rel))
			if home != "" {
				candidates = append(candidates, filepath.Join(home, "Applications", rel))
			}
		}
	case "windows":
		roots := []string{
			os.Getenv("ProgramFiles"),
			os.Getenv("ProgramFiles(x86)"),
			os.Getenv("LocalAppData"),
		}
		relPaths := []string{
			`Google\Chrome\Application\chrome.exe`,
			`Chromium\Application\chrome.exe`,
			`Microsoft\Edge\Application\msedge.exe`,
			`BraveSoftware\Brave-Browser\Application\brave.exe`,
		}
		for _, root := range roots {
			if strings.TrimSpace(root) == "" {
				continue
			}
			for _, rel := range relPaths {
				candidates = append(candidates, filepath.Join(root, rel))
			}
		}
	default:
		candidates = append(candidates,
			"/usr/bin/google-chrome",
			"/usr/bin/google-chrome-stable",
			"/usr/bin/chromium",
			"/usr/bin/chromium-browser",
			"/snap/bin/chromium",
			"/usr/bin/microsoft-edge",
			"/usr/bin/brave-browser",
		)
	}

	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c, nil
		}
	}

	for _, binName := range []string{
		"google-chrome",
		"google-chrome-stable",
		"chromium",
		"chromium-browser",
		"chrome",
		"msedge",
		"microsoft-edge",
		"brave-browser",
	} {
		if path, err := exec.LookPath(binName); err == nil && path != "" {
			return path, nil
		}
	}

	return "", errors.New("未找到本机 Chrome / Edge / Brave 浏览器，请安装 Chrome 或设置环境变量 AISTUDIO2API_CHROME_PATH")
}

// Login 启动本机 Chrome 隔离窗口引导用户登录 Google AI Studio，并在登录完成后自动拉取 Cookie 与 StorageState
func (driver *NativeLoginDriver) Login(ctx context.Context, request IsolatedLoginRequest) (IsolatedLoginResult, error) {
	if runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return IsolatedLoginResult{}, errors.New("当前服务器无图形桌面环境（缺少 DISPLAY / WAYLAND_DISPLAY），无法弹出本机 Chrome 窗口，请粘贴 Cookie 导入")
	}

	chromeBin := strings.TrimSpace(driver.chromePath)
	if chromeBin != "" {
		if info, statErr := os.Stat(chromeBin); statErr != nil || info.IsDir() {
			chromeBin = ""
		}
	}
	if chromeBin == "" {
		var err error
		chromeBin, err = FindLocalChromeBinary()
		if err != nil {
			return IsolatedLoginResult{}, err
		}
	}

	timeout := driver.timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	loginCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	userDataDir, err := os.MkdirTemp("", "aistudio2api-chrome-isolated-*")
	if err != nil {
		return IsolatedLoginResult{}, fmt.Errorf("创建临时 Chrome 隔离目录: %w", err)
	}
	defer func() {
		for range 6 {
			if err := os.RemoveAll(userDataDir); err == nil {
				return
			}
			time.Sleep(150 * time.Millisecond)
		}
	}()

	args := []string{
		"--user-data-dir=" + userDataDir,
		"--remote-debugging-port=0",
		"--disable-blink-features=AutomationControlled",
		"--disable-features=EnableBoundSessionCredentials,DeviceBoundSessions,PersistDeviceBoundSessions,EnableChromeRefreshTokenBinding",
		"--exclude-switches=enable-automation",
		"--no-first-run",
		"--no-default-browser-check",
		"--new-window",
	}
	if proxyArg, stopProxy, proxyErr := prepareChromeProxyArg(request.Proxy); proxyErr != nil {
		return IsolatedLoginResult{}, fmt.Errorf("准备登录代理失败: %w", proxyErr)
	} else if proxyArg != "" {
		if stopProxy != nil {
			defer stopProxy()
		}
		args = append(args, "--proxy-server="+proxyArg)
	}
	if locale := strings.TrimSpace(request.Locale); locale != "" {
		args = append(args, "--lang="+locale)
	}
	startURL := camoufoxnative.NewChatURLForAuthUser(request.AuthUser)
	reuseCookies := request.ReuseSession && (len(request.StorageState.Cookies) > 0 || len(request.StorageState.Origins) > 0)
	if !reuseCookies && request.ReuseSession && strings.Contains(strings.TrimSpace(request.Email), "@") {
		encodedTarget := url.QueryEscape(startURL)
		startURL = "https://accounts.google.com/ServiceLogin?continue=" + encodedTarget +
			"&followup=" + encodedTarget +
			"&ltmpl=aistudio&Email=" + url.QueryEscape(strings.TrimSpace(request.Email))
	}
	if reuseCookies {
		args = append(args, "about:blank")
	} else {
		args = append(args, startURL)
	}

	cmd := exec.Command(chromeBin, args...)
	if err := cmd.Start(); err != nil {
		return IsolatedLoginResult{}, fmt.Errorf("启动本机 Chrome 隔离窗口失败: %w", err)
	}

	var exited atomic.Bool
	var exitMu sync.Mutex
	var exitErr error
	waitDone := make(chan struct{})
	go func() {
		err := cmd.Wait()
		exitMu.Lock()
		exitErr = err
		exitMu.Unlock()
		exited.Store(true)
		close(waitDone)
	}()
	readExitErr := func() error {
		exitMu.Lock()
		defer exitMu.Unlock()
		return exitErr
	}

	sessions := newCDPSessionPool()
	var debugPort atomic.Int64
	var closeOnce sync.Once
	var closeBrowserErr error
	closeBrowser := func(pageWS string) error {
		closeOnce.Do(func() {
			sessions.closeAll()
			targetWS := strings.TrimSpace(pageWS)
			if targetWS == "" {
				if port := int(debugPort.Load()); port > 0 {
					targetWS = discoverBrowserWSURL(port)
				}
			}
			if targetWS != "" {
				closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = cdpCloseBrowser(closeCtx, targetWS)
				closeCancel()
			}
			if !exited.Load() && cmd.Process != nil {
				if runtime.GOOS == "windows" {
					_ = exec.Command("taskkill", "/F", "/T", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
				}
				_ = cmd.Process.Kill()
			}
			select {
			case <-waitDone:
			case <-time.After(3 * time.Second):
			}
		})
		return closeBrowserErr
	}
	defer func() {
		_ = closeBrowser("")
	}()

	port, detached, err := waitForDevToolsActivePortWithGrace(loginCtx, userDataDir, &exited, waitDone, readExitErr, 8*time.Second)
	if err != nil {
		return IsolatedLoginResult{}, err
	}
	debugPort.Store(int64(port))

	// 阶段 1：如启用会话复用则先注入已有 Cookie / localStorage 再导航；随后轮询等待进入 AI Studio 且输入框就绪
	var activePageWS string
	var verifiedEmail string
	var verifiedPageURL string
	var capturedState StorageState
	var promptReadySince time.Time
	var driveError string

	httpClient := &http.Client{Timeout: 3 * time.Second}
	if reuseCookies {
		var initPageWS string
		for initPageWS == "" {
			if err := loginCtx.Err(); err != nil {
				return IsolatedLoginResult{}, fmt.Errorf("等待 Chrome 窗口就绪超时或已取消: %w", err)
			}
			if targets, listErr := listCDPTargets(loginCtx, httpClient, port); listErr == nil {
				for i := range targets {
					if targets[i].Type == "page" && targets[i].WebSocketDebuggerURL != "" {
						initPageWS = targets[i].WebSocketDebuggerURL
						break
					}
				}
			}
			if initPageWS != "" {
				break
			}
			if !detached && exited.Load() {
				return IsolatedLoginResult{}, errors.New("Chrome 登录窗口已关闭，登录已取消")
			}
			select {
			case <-loginCtx.Done():
				return IsolatedLoginResult{}, loginCtx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
		_ = sessions.installVerifyState(loginCtx, initPageWS, request.StorageState)
		if err := sessions.navigate(loginCtx, initPageWS, startURL); err != nil {
			return IsolatedLoginResult{}, fmt.Errorf("导航 AI Studio 登录页失败: %w", err)
		}
	}
	consecutiveCDPErrors := 0
	for {
		if err := loginCtx.Err(); err != nil {
			return IsolatedLoginResult{}, fmt.Errorf("等待 Chrome 窗口登录超时或已取消: %w", err)
		}

		targets, err := listCDPTargets(loginCtx, httpClient, port)
		if err != nil {
			consecutiveCDPErrors++
			if !detached && exited.Load() {
				return IsolatedLoginResult{}, errors.New("Chrome 登录窗口已关闭，登录已取消")
			}
			if detached && consecutiveCDPErrors >= 3 {
				return IsolatedLoginResult{}, errors.New("Chrome 登录窗口已关闭，登录已取消")
			}
			select {
			case <-loginCtx.Done():
				return IsolatedLoginResult{}, loginCtx.Err()
			case <-time.After(400 * time.Millisecond):
				continue
			}
		}
		consecutiveCDPErrors = 0
		if !detached && exited.Load() {
			// 原进程已退出但同目录的 CDP 服务仍存活（例如 Windows Chrome 降权重启子进程），切换为 CDP 存活检测
			detached = true
		}

		activeWS := make(map[string]struct{}, len(targets))
		var aiStudioTarget *cdpPageTarget
		for i := range targets {
			t := &targets[i]
			if t.Type == "page" && t.WebSocketDebuggerURL != "" {
				activeWS[t.WebSocketDebuggerURL] = struct{}{}
				sessions.ensureStealth(loginCtx, t.WebSocketDebuggerURL)
				if strings.HasPrefix(t.URL, aiStudioBasePrefix) {
					aiStudioTarget = t
				}
			}
		}
		sessions.prune(activeWS)
		if aiStudioTarget == nil {
			promptReadySince = time.Time{}
			select {
			case <-loginCtx.Done():
				return IsolatedLoginResult{}, loginCtx.Err()
			case <-time.After(450 * time.Millisecond):
				continue
			}
		}
		activePageWS = aiStudioTarget.WebSocketDebuggerURL

		// 阶段 2：检查 AI Studio 提示词输入框是否已就绪（无条款/引导弹窗遮挡）并读取 GenerateAccessToken 状态
		state, info, err := sessions.inspectAIStudioPage(loginCtx, activePageWS)
		if err == nil && len(state.Cookies) > 0 && info.HasPrompt {
			if promptReadySince.IsZero() {
				promptReadySince = time.Now()
			}
			if _, signErr := NewSigner().Authorization(state); signErr == nil {
				email := strings.ToLower(strings.TrimSpace(info.Email))
				if email == "" && time.Since(promptReadySince) > 1500*time.Millisecond {
					email, _ = resolveEmailViaHTTP(loginCtx, &state, request.Proxy)
				}
				if email != "" && strings.Contains(email, "@") {
					// 等待页面发出 GenerateAccessToken 请求以判断 Google Drive 是否已授权
					if info.AccessTokenStatus == 0 && time.Since(promptReadySince) < 3500*time.Millisecond {
						select {
						case <-loginCtx.Done():
							return IsolatedLoginResult{}, loginCtx.Err()
						case <-time.After(400 * time.Millisecond):
							continue
						}
					}
					verifiedEmail = email
					verifiedPageURL = info.Href
					if info.AccessTokenStatus == http.StatusUnauthorized {
						// 阶段 3：与原版一致，新账号未授权 Google Drive 时自动跳转 /library 点击 Allow Drive access 并完成 OAuth 授权弹窗
						if authErr := authorizeDriveOverCDP(loginCtx, sessions, httpClient, port, activePageWS, verifiedEmail, &exited, detached); authErr != nil {
							driveError = authErr.Error()
						}
						if refreshedState, refreshedInfo, refreshErr := sessions.inspectAIStudioPage(loginCtx, activePageWS); refreshErr == nil && len(refreshedState.Cookies) > 0 {
							state = refreshedState
							if refreshedInfo.Href != "" {
								verifiedPageURL = refreshedInfo.Href
							}
						}
					}
					capturedState = state
					break
				}
			}
		} else {
			promptReadySince = time.Time{}
		}

		select {
		case <-loginCtx.Done():
			return IsolatedLoginResult{}, loginCtx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}

	closeErr := closeBrowser(activePageWS)
	capturedState.SetAuthExtension(AuthExtension{
		Source: AuthSource{
			Browser: "chrome-incognito",
			Email:   verifiedEmail,
		},
	})
	var closeErrText string
	if closeErr != nil {
		closeErrText = closeErr.Error()
	}
	return IsolatedLoginResult{
		StorageState: capturedState,
		Email:        verifiedEmail,
		PageURL:      verifiedPageURL,
		VerifiedAt:   time.Now().UTC(),
		DriveError:   driveError,
		CloseError:   closeErrText,
	}, nil
}

type cdpPageTarget struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

func readDevToolsActivePort(portFile string) (int, bool) {
	data, err := os.ReadFile(portFile)
	if err != nil {
		return 0, false
	}
	line, rest, hasNewline := strings.Cut(string(data), "\n")
	if !hasNewline || strings.TrimSpace(rest) == "" {
		return 0, false
	}
	port, convErr := strconv.Atoi(strings.TrimSpace(line))
	if convErr != nil || port <= 0 || port > 65535 {
		return 0, false
	}
	return port, true
}

func waitForDevToolsActivePort(ctx context.Context, userDataDir string, exited *atomic.Bool) (int, error) {
	port, _, err := waitForDevToolsActivePortWithGrace(ctx, userDataDir, exited, nil, nil, 8*time.Second)
	return port, err
}

func waitForDevToolsActivePortWithGrace(
	ctx context.Context,
	userDataDir string,
	exited *atomic.Bool,
	waitDone <-chan struct{},
	exitErrFn func() error,
	exitGrace time.Duration,
) (int, bool, error) {
	portFile := filepath.Join(userDataDir, "DevToolsActivePort")
	if exitGrace <= 0 {
		exitGrace = 8 * time.Second
	}
	var exitedAt time.Time
	for {
		if port, ok := readDevToolsActivePort(portFile); ok {
			return port, exited != nil && exited.Load(), nil
		}
		if err := ctx.Err(); err != nil {
			return 0, false, fmt.Errorf("等待 Chrome 调试端口超时: %w", err)
		}
		if exited != nil && exited.Load() {
			if exitedAt.IsZero() {
				exitedAt = time.Now()
			} else if time.Since(exitedAt) >= exitGrace {
				var exitDetail error
				if exitErrFn != nil {
					exitDetail = exitErrFn()
				}
				if exitDetail != nil {
					return 0, false, fmt.Errorf("Chrome 隔离窗口启动后立即退出（%v）（请确认本机 Chrome 可正常打开）", exitDetail)
				}
				return 0, false, errors.New("Chrome 隔离窗口启动后立即退出（请确认本机 Chrome 可正常打开）")
			}
		}
		pollDelay := 120 * time.Millisecond
		if waitDone != nil && exitedAt.IsZero() {
			select {
			case <-ctx.Done():
				return 0, false, ctx.Err()
			case <-waitDone:
				exitedAt = time.Now()
			case <-time.After(pollDelay):
			}
			continue
		}
		select {
		case <-ctx.Done():
			return 0, false, ctx.Err()
		case <-time.After(pollDelay):
		}
	}
}

func discoverBrowserWSURL(port int) string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	client := &http.Client{Timeout: time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/json/version", port), nil)
	if err == nil {
		if resp, doErr := client.Do(req); doErr == nil {
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				var version struct {
					WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
				}
				if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&version) == nil && strings.TrimSpace(version.WebSocketDebuggerURL) != "" {
					return strings.TrimSpace(version.WebSocketDebuggerURL)
				}
			}
		}
	}
	if targets, err := listCDPTargets(ctx, client, port); err == nil && len(targets) > 0 {
		return strings.TrimSpace(targets[0].WebSocketDebuggerURL)
	}
	return ""
}
func listCDPTargets(ctx context.Context, client *http.Client, port int) ([]cdpPageTarget, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/json/list", port), nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	var targets []cdpPageTarget
	if err := json.Unmarshal(body, &targets); err != nil {
		return nil, err
	}
	return targets, nil
}

type cdpPageInspection struct {
	Ready             bool          `json:"ready"`
	Email             string        `json:"email"`
	HasPrompt         bool          `json:"hasPrompt"`
	HasDialog         bool          `json:"hasDialog"`
	AccessTokenStatus int           `json:"accessTokenStatus"`
	LS                []StorageItem `json:"ls"`
	Href              string        `json:"href"`
}

type cdpTargetSession struct {
	mu        sync.Mutex
	wsURL     string
	conn      *websocket.Conn
	nextID    int
	stealthed bool
}

type cdpSessionPool struct {
	mu       sync.Mutex
	sessions map[string]*cdpTargetSession
}

func newCDPSessionPool() *cdpSessionPool {
	return &cdpSessionPool{sessions: make(map[string]*cdpTargetSession)}
}

func (p *cdpSessionPool) get(wsURL string) *cdpTargetSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := p.sessions[wsURL]; ok {
		return s
	}
	s := &cdpTargetSession{wsURL: wsURL}
	p.sessions[wsURL] = s
	return s
}

func (p *cdpSessionPool) prune(activeWS map[string]struct{}) {
	p.mu.Lock()
	var stale []*cdpTargetSession
	for wsURL, s := range p.sessions {
		if _, ok := activeWS[wsURL]; !ok {
			delete(p.sessions, wsURL)
			stale = append(stale, s)
		}
	}
	p.mu.Unlock()
	for _, s := range stale {
		s.close()
	}
}

func (p *cdpSessionPool) closeAll() {
	p.mu.Lock()
	all := make([]*cdpTargetSession, 0, len(p.sessions))
	for wsURL, s := range p.sessions {
		delete(p.sessions, wsURL)
		all = append(all, s)
	}
	p.mu.Unlock()
	for _, s := range all {
		s.close()
	}
}

func (s *cdpTargetSession) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		_ = s.conn.Close()
		s.conn = nil
	}
	s.stealthed = false
}

func (s *cdpTargetSession) dialLocked(ctx context.Context) error {
	if s.conn != nil {
		return nil
	}
	dialer := websocket.Dialer{HandshakeTimeout: 2 * time.Second}
	conn, _, err := dialer.DialContext(ctx, s.wsURL, nil)
	if err != nil {
		return err
	}
	s.conn = conn
	s.stealthed = false
	return nil
}

func (s *cdpTargetSession) callLocked(ctx context.Context, method string, params any, result any) error {
	reused := s.conn != nil
	if err := s.dialLocked(ctx); err != nil {
		return err
	}
	s.nextID++
	err := cdpCall(ctx, s.conn, s.nextID, method, params, result)
	if err != nil {
		_ = s.conn.Close()
		s.conn = nil
		s.stealthed = false
		if reused && ctx.Err() == nil {
			if dialErr := s.dialLocked(ctx); dialErr != nil {
				return err
			}
			s.nextID++
			if retryErr := cdpCall(ctx, s.conn, s.nextID, method, params, result); retryErr != nil {
				_ = s.conn.Close()
				s.conn = nil
				s.stealthed = false
				return retryErr
			}
			return nil
		}
		return err
	}
	return nil
}

func (s *cdpTargetSession) call(ctx context.Context, method string, params any, result any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.callLocked(ctx, method, params, result)
}

func (p *cdpSessionPool) ensureStealth(ctx context.Context, pageWS string) {
	if pageWS == "" {
		return
	}
	s := p.get(pageWS)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil && s.stealthed {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := s.dialLocked(callCtx); err != nil {
		return
	}
	var out map[string]any
	if err := s.callLocked(callCtx, "Page.enable", map[string]any{}, &out); err != nil {
		return
	}
	if err := s.callLocked(callCtx, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": stealthInitScript,
	}, &out); err != nil {
		return
	}
	_ = s.callLocked(callCtx, "Runtime.evaluate", map[string]any{
		"expression": stealthInitScript,
	}, &out)
	s.stealthed = true
}

func (p *cdpSessionPool) inspectAIStudioPage(ctx context.Context, pageWS string) (StorageState, cdpPageInspection, error) {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	s := p.get(pageWS)
	s.mu.Lock()
	defer s.mu.Unlock()

	var rawCookies struct {
		Cookies []struct {
			Name         string  `json:"name"`
			Value        string  `json:"value"`
			Domain       string  `json:"domain"`
			Path         string  `json:"path"`
			Expires      float64 `json:"expires"`
			HTTPOnly     bool    `json:"httpOnly"`
			Secure       bool    `json:"secure"`
			SameSite     string  `json:"sameSite"`
			PartitionKey any     `json:"partitionKey"`
		} `json:"cookies"`
	}
	if err := s.callLocked(callCtx, "Network.getAllCookies", map[string]any{}, &rawCookies); err != nil {
		return StorageState{}, cdpPageInspection{}, err
	}

	cookies := make([]StateCookie, 0, len(rawCookies.Cookies))
	for _, item := range rawCookies.Cookies {
		if item.Name == "" || item.Domain == "" {
			continue
		}
		path := item.Path
		if path == "" {
			path = "/"
		}
		expires := item.Expires
		if expires <= 0 {
			expires = -1
		}
		sameSite := strings.ToLower(strings.TrimSpace(item.SameSite))
		switch sameSite {
		case "none":
			sameSite = "None"
		case "lax":
			sameSite = "Lax"
		case "strict":
			sameSite = "Strict"
		default:
			sameSite = ""
		}
		partKey, _ := item.PartitionKey.(string)
		if partKey == "" {
			if pkMap, ok := item.PartitionKey.(map[string]any); ok {
				if hasCrossSite, _ := pkMap["hasCrossSiteAncestor"].(bool); hasCrossSite {
					continue
				}
				partKey, _ = pkMap["topLevelSite"].(string)
			}
		}
		cookies = append(cookies, StateCookie{
			Name:         item.Name,
			Value:        item.Value,
			Domain:       item.Domain,
			Path:         path,
			Expires:      expires,
			HTTPOnly:     item.HTTPOnly,
			Secure:       item.Secure,
			SameSite:     sameSite,
			PartitionKey: partKey,
		})
	}
	sort.SliceStable(cookies, func(i, j int) bool {
		if cookies[i].Domain != cookies[j].Domain {
			return cookies[i].Domain < cookies[j].Domain
		}
		if cookies[i].Name != cookies[j].Name {
			return cookies[i].Name < cookies[j].Name
		}
		return cookies[i].Path < cookies[j].Path
	})

	var evalResp struct {
		Result struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"result"`
	}
	if !s.stealthed {
		var stealthOut map[string]any
		_ = s.callLocked(callCtx, "Runtime.evaluate", map[string]any{
			"expression": stealthInitScript,
		}, &stealthOut)
	}

	var info cdpPageInspection
	if err := s.callLocked(callCtx, "Runtime.evaluate", map[string]any{
		"expression":    pageInspectExpression,
		"returnByValue": true,
	}, &evalResp); err == nil && evalResp.Result.Value != "" {
		_ = json.Unmarshal([]byte(evalResp.Result.Value), &info)
	}

	var origins []StorageOrigin
	if len(info.LS) > 0 {
		origins = []StorageOrigin{{
			Origin:       aiStudioOriginURL,
			LocalStorage: info.LS,
		}}
	}
	state := StorageState{
		Cookies: cookies,
		Origins: origins,
	}
	info.Email = strings.ToLower(strings.TrimSpace(info.Email))
	return state, info, nil
}

func resolveEmailViaHTTP(ctx context.Context, state *StorageState, proxy string) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	client, err := NewProxyHTTPClient(proxy)
	if err != nil {
		return "", err
	}
	defer client.CloseIdleConnections()
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}

	cookieHeader, err := state.CookieHeader(aiStudioOriginURL+"/prompts/new_chat", time.Now())
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, aiStudioOriginURL+"/prompts/new_chat", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Cookie", cookieHeader)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", err
	}
	match := wizEmailPattern.FindSubmatch(body)
	if len(match) < 2 {
		return "", errors.New("email not found in WIZ_global_data")
	}
	var email string
	if err := json.Unmarshal(match[1], &email); err != nil {
		return "", err
	}
	return strings.ToLower(strings.TrimSpace(email)), nil
}

// Verify 启动隔离本机 Chrome 窗口，注入已有账户 Cookie 与 localStorage 后直接打开 AI Studio 验证页，
// 在页面离开验证页或定时轮询时回调 CheckVerification 自动核对，返回结束时账户是否仍需验证
func (d *NativeLoginDriver) Verify(ctx context.Context, request AccountVerifyRequest) (bool, error) {
	if !camoufoxnative.HasDisplay() {
		return true, camoufoxnative.ErrNoDisplay
	}
	if len(request.StorageState.Cookies) == 0 {
		return true, errors.New("账户没有可用于验证的 Cookie")
	}
	chromeBin := strings.TrimSpace(d.chromePath)
	if chromeBin == "" {
		var err error
		chromeBin, err = FindLocalChromeBinary()
		if err != nil {
			return true, err
		}
	}

	timeout := 15 * time.Minute
	verifyCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	userDataDir, err := os.MkdirTemp("", "aistudio2api-chrome-verify-*")
	if err != nil {
		return true, fmt.Errorf("创建隔离 Chrome 验证目录失败: %w", err)
	}
	defer func() {
		for range 6 {
			if err := os.RemoveAll(userDataDir); err == nil {
				return
			}
			time.Sleep(150 * time.Millisecond)
		}
	}()

	args := []string{
		"--user-data-dir=" + userDataDir,
		"--remote-debugging-port=0",
		"--disable-blink-features=AutomationControlled",
		"--disable-features=EnableBoundSessionCredentials,DeviceBoundSessions,PersistDeviceBoundSessions,EnableChromeRefreshTokenBinding",
		"--exclude-switches=enable-automation",
		"--no-first-run",
		"--no-default-browser-check",
		"--new-window",
	}
	if proxyArg, stopProxy, proxyErr := prepareChromeProxyArg(request.Proxy); proxyErr != nil {
		return true, fmt.Errorf("准备验证代理失败: %w", proxyErr)
	} else if proxyArg != "" {
		if stopProxy != nil {
			defer stopProxy()
		}
		args = append(args, "--proxy-server="+proxyArg)
	}
	if locale := strings.TrimSpace(request.Locale); locale != "" {
		args = append(args, "--lang="+locale)
	}
	args = append(args, "about:blank")

	cmd := exec.Command(chromeBin, args...)
	if err := cmd.Start(); err != nil {
		return true, fmt.Errorf("启动本机 Chrome 验证窗口失败: %w", err)
	}

	var exited atomic.Bool
	var exitMu sync.Mutex
	var exitErr error
	waitDone := make(chan struct{})
	go func() {
		err := cmd.Wait()
		exitMu.Lock()
		exitErr = err
		exitMu.Unlock()
		exited.Store(true)
		close(waitDone)
	}()
	readExitErr := func() error {
		exitMu.Lock()
		defer exitMu.Unlock()
		return exitErr
	}

	verifySessions := newCDPSessionPool()
	var debugPort atomic.Int64
	defer func() {
		verifySessions.closeAll()
		if port := int(debugPort.Load()); port > 0 {
			if targetWS := discoverBrowserWSURL(port); targetWS != "" {
				closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = cdpCloseBrowser(closeCtx, targetWS)
				closeCancel()
			}
		}
		if !exited.Load() && cmd.Process != nil {
			if runtime.GOOS == "windows" {
				_ = exec.Command("taskkill", "/F", "/T", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
			}
			_ = cmd.Process.Kill()
		}
		select {
		case <-waitDone:
		case <-time.After(3 * time.Second):
		}
	}()

	port, detached, err := waitForDevToolsActivePortWithGrace(verifyCtx, userDataDir, &exited, waitDone, readExitErr, 8*time.Second)
	if err != nil {
		return true, err
	}
	debugPort.Store(int64(port))

	httpClient := &http.Client{Timeout: 3 * time.Second}
	var mainPageWS string
	for mainPageWS == "" {
		if verifyCtx.Err() != nil {
			return true, nil
		}
		targets, listErr := listCDPTargets(verifyCtx, httpClient, port)
		if listErr == nil {
			for i := range targets {
				if targets[i].Type == "page" && targets[i].WebSocketDebuggerURL != "" {
					mainPageWS = targets[i].WebSocketDebuggerURL
					break
				}
			}
		}
		if mainPageWS != "" {
			break
		}
		if !detached && exited.Load() {
			return true, nil
		}
		select {
		case <-verifyCtx.Done():
			return true, nil
		case <-time.After(200 * time.Millisecond):
		}
	}

	if err := verifySessions.installVerifyState(verifyCtx, mainPageWS, request.StorageState); err != nil {
		return true, fmt.Errorf("注入账户验证 Cookie 失败: %w", err)
	}
	verifyURL := camoufoxnative.VerificationURLForAuthUser(request.AuthUser)
	if err := verifySessions.navigate(verifyCtx, mainPageWS, verifyURL); err != nil {
		return true, fmt.Errorf("打开账户验证页失败: %w", err)
	}

	pollInterval := request.PollInterval
	if pollInterval <= 0 {
		pollInterval = 10 * time.Second
	}
	if request.OnVerifyStep != nil {
		request.OnVerifyStep("verify")
	}
	sawVerifyPage := false
	checkedAppPage := false
	lastCheck := time.Now()
	consecutiveErrors := 0

	for {
		if verifyCtx.Err() != nil {
			return true, nil
		}
		targets, listErr := listCDPTargets(verifyCtx, httpClient, port)
		if listErr != nil {
			consecutiveErrors++
			if (!detached && exited.Load()) || (detached && consecutiveErrors >= 3) {
				return true, nil
			}
			select {
			case <-verifyCtx.Done():
				return true, nil
			case <-time.After(400 * time.Millisecond):
				continue
			}
		}
		consecutiveErrors = 0
		if !detached && exited.Load() {
			detached = true
		}

		var page *cdpPageTarget
		for i := range targets {
			if targets[i].Type != "page" || targets[i].WebSocketDebuggerURL == "" {
				continue
			}
			if isAIStudioHostURL(targets[i].URL) {
				page = &targets[i]
				break
			}
			if page == nil {
				page = &targets[i]
			}
		}
		if page == nil {
			return true, nil
		}
		pageURL := strings.TrimSpace(page.URL)
		isVerify := isChromeVerifyURL(pageURL)
		isApp := isAIStudioHostURL(pageURL) && !isVerify
		if isVerify {
			sawVerifyPage = true
			checkedAppPage = false
		}
		leftVerify := isApp && (sawVerifyPage || !checkedAppPage)
		due := time.Since(lastCheck) >= pollInterval
		if request.CheckVerification != nil && (leftVerify || due) {
			var latest StorageState
			if captured, _, capErr := verifySessions.inspectAIStudioPage(verifyCtx, page.WebSocketDebuggerURL); capErr == nil {
				latest = captured
			}
			if request.OnVerifyStep != nil {
				request.OnVerifyStep("verifying")
			}
			needVerify, checkErr := request.CheckVerification(verifyCtx, latest)
			lastCheck = time.Now()
			if checkErr == nil && !needVerify {
				return false, nil
			}
			if verifyCtx.Err() != nil {
				return true, nil
			}
			if leftVerify {
				sawVerifyPage = false
				checkedAppPage = true
			}
			if request.OnVerifyStep != nil {
				request.OnVerifyStep("verify")
			}
		}
		select {
		case <-verifyCtx.Done():
			return true, nil
		case <-time.After(400 * time.Millisecond):
		}
	}
}

func isAIStudioHostURL(rawURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	return strings.EqualFold(parsed.Hostname(), "aistudio.google.com")
}

func isChromeVerifyURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(parsed.Hostname(), "aistudio.google.com") {
		return false
	}
	cleanPath := strings.TrimSuffix(parsed.Path, "/")
	return cleanPath == "/verify-account" || strings.HasSuffix(cleanPath, "/verify-account")
}

func (p *cdpSessionPool) installVerifyState(ctx context.Context, pageWS string, state StorageState) error {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	s := p.get(pageWS)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.dialLocked(callCtx); err != nil {
		return err
	}

	var out map[string]any
	_ = s.callLocked(callCtx, "Page.enable", map[string]any{}, &out)
	_ = s.callLocked(callCtx, "Network.enable", map[string]any{}, &out)
	if err := s.callLocked(callCtx, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": stealthInitScript,
	}, &out); err == nil {
		s.stealthed = true
	}

	// 恢复各 origin 的 localStorage
	values := make(map[string]map[string]string, len(state.Origins))
	for _, origin := range state.Origins {
		if len(origin.LocalStorage) == 0 {
			continue
		}
		items := make(map[string]string, len(origin.LocalStorage))
		for _, item := range origin.LocalStorage {
			items[item.Name] = item.Value
		}
		values[origin.Origin] = items
	}
	if len(values) > 0 {
		if encoded, mErr := json.Marshal(values); mErr == nil {
			lsScript := fmt.Sprintf(`(() => { try { const all = %s; const cur = all[location.origin]; if (!cur) return; for (const [k, v] of Object.entries(cur)) { if (localStorage.getItem(k) === null) localStorage.setItem(k, v); } } catch {} })();`, encoded)
			_ = s.callLocked(callCtx, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
				"source": lsScript,
			}, &out)
		}
	}

	cookies := make([]map[string]any, 0, len(state.Cookies))
	nowSec := float64(time.Now().Unix())
	for _, item := range state.Cookies {
		if item.Name == "" || item.Domain == "" {
			continue
		}
		if item.Expires > 0 && item.Expires <= nowSec {
			continue
		}
		path := item.Path
		if path == "" {
			path = "/"
		}
		c := map[string]any{
			"name":     item.Name,
			"value":    item.Value,
			"domain":   item.Domain,
			"path":     path,
			"httpOnly": item.HTTPOnly,
			"secure":   item.Secure,
		}
		if item.Expires > 0 {
			c["expires"] = item.Expires
		}
		switch strings.ToLower(strings.TrimSpace(item.SameSite)) {
		case "strict":
			c["sameSite"] = "Strict"
		case "lax":
			c["sameSite"] = "Lax"
		case "none":
			if item.Secure {
				c["sameSite"] = "None"
			}
		}
		cookies = append(cookies, c)
	}
	if len(cookies) > 0 {
		if err := s.callLocked(callCtx, "Network.setCookies", map[string]any{"cookies": cookies}, &out); err != nil {
			return err
		}
	}
	return nil
}

func cdpCloseBrowser(ctx context.Context, pageWS string) error {
	dialer := websocket.Dialer{HandshakeTimeout: 2 * time.Second}
	conn, _, err := dialer.DialContext(ctx, pageWS, nil)
	if err != nil {
		return err
	}
	defer conn.Close()
	var out map[string]any
	return cdpCall(ctx, conn, 99, "Browser.close", map[string]any{}, &out)
}

const stealthInitScript = `(() => {
  try {
    Object.defineProperty(navigator, 'webdriver', { get: () => undefined });
  } catch {}
  try {
    delete Object.getPrototypeOf(navigator).webdriver;
  } catch {}
  try {
    for (const k of Object.keys(window)) {
      if (k.startsWith('cdc_') || k.startsWith('$cdc_')) {
        try { delete window[k]; } catch {}
      }
    }
  } catch {}
  try {
    if (!window.__aistudio_xhr_hooked) {
      window.__aistudio_xhr_hooked = true;
      const origOpen = XMLHttpRequest.prototype.open;
      XMLHttpRequest.prototype.open = function(method, url, ...rest) {
        try {
          if (typeof url === 'string' && url.includes('/GenerateAccessToken')) {
            this.addEventListener('loadend', () => {
              if (this.status > 0) {
                window.__aistudio_access_token_status = this.status;
              }
            });
          }
        } catch {}
        return origOpen.call(this, method, url, ...rest);
      };
      const origFetch = window.fetch;
      if (typeof origFetch === 'function') {
        window.fetch = async function(input, init) {
          const resp = await origFetch.call(this, input, init);
          try {
            const url = typeof input === 'string' ? input : (input && input.url) || '';
            if (url.includes('/GenerateAccessToken') && resp && resp.status > 0) {
              window.__aistudio_access_token_status = resp.status;
            }
          } catch {}
          return resp;
        };
      }
    }
  } catch {}
})();`


const driveAccessButtonExpr = `(() => {
  const visible = el => {
    if (!el) return false;
    const box = el.getBoundingClientRect();
    if (box.width <= 0 || box.height <= 0) return false;
    const hit = document.elementFromPoint(box.left + box.width / 2, box.top + box.height / 2);
    return Boolean(hit && (el.contains(hit) || hit.contains(el)));
  };
  const candidates = [...document.querySelectorAll('button[aria-label="Allow Drive access"], button')];
  return candidates.find(btn => {
    const text = ((btn.getAttribute('aria-label') || '') + ' ' + (btn.innerText || '')).trim();
    return /Allow Drive access|Enable Drive|允许访问|云端硬盘/i.test(text) && visible(btn);
  }) || null;
})()`

const driveApproveButtonExpr = `(() => {
  const visible = el => {
    if (!el) return false;
    const box = el.getBoundingClientRect();
    return box.width > 0 && box.height > 0 && !el.matches(':disabled') && !el.closest('[aria-disabled="true"]');
  };
  const direct = document.querySelector('#submit_approve_access');
  if (visible(direct)) return direct;
  const candidates = [...document.querySelectorAll('div[data-continue-button] button, button[jsname], button, input[type="submit"]')];
  return candidates.find(btn => {
    if (!visible(btn)) return false;
    const text = ((btn.getAttribute('aria-label') || '') + ' ' + (btn.innerText || btn.value || '')).trim();
    return /^(Allow|Continue|允许|继续)$/i.test(text);
  }) || null;
})()`

func authorizeDriveOverCDP(
	ctx context.Context,
	sessions *cdpSessionPool,
	httpClient *http.Client,
	debugPort int,
	mainPageWS string,
	email string,
	exited *atomic.Bool,
	detached bool,
) error {
	driveCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	initialTargets, err := listCDPTargets(driveCtx, httpClient, debugPort)
	if err != nil {
		return err
	}
	knownIDs := make(map[string]struct{}, len(initialTargets))
	for _, t := range initialTargets {
		knownIDs[t.ID] = struct{}{}
	}

	if err := sessions.navigate(driveCtx, mainPageWS, aiStudioOriginURL+"/library"); err != nil {
		return fmt.Errorf("导航至 /library 授权 Drive: %w", err)
	}

	// 等待 /library 页面出现 Allow Drive access 按钮并点击打开 OAuth 授权弹窗
	var popupTarget *cdpPageTarget
	for popupTarget == nil {
		if err := driveCtx.Err(); err != nil {
			return fmt.Errorf("等待 Drive 授权弹窗超时: %w", err)
		}
		if !detached && exited.Load() {
			if _, err := listCDPTargets(driveCtx, httpClient, debugPort); err != nil {
				return errors.New("浏览器窗口已关闭")
			}
			detached = true
		}
		_ = sessions.clickElement(driveCtx, mainPageWS, driveAccessButtonExpr)

		waitPopupDeadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(waitPopupDeadline) {
			targets, err := listCDPTargets(driveCtx, httpClient, debugPort)
			if err == nil {
				for i := range targets {
					t := &targets[i]
					if t.Type == "page" && t.WebSocketDebuggerURL != "" {
						sessions.ensureStealth(driveCtx, t.WebSocketDebuggerURL)
						if _, known := knownIDs[t.ID]; !known {
							popupTarget = t
							break
						}
					}
				}
			}
			if popupTarget != nil {
				break
			}
			select {
			case <-driveCtx.Done():
				return driveCtx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
	}

	// 在 OAuth 授权弹窗中自动选择当前登录邮箱并点击同意（同时允许用户手动点击），直到弹窗关闭
	emailJSON, _ := json.Marshal(strings.ToLower(strings.TrimSpace(email)))
	accountSelectExpr := fmt.Sprintf(`((email) => {
  const items = [...document.querySelectorAll('[data-email]')];
  return items.find(item => (item.getAttribute('data-email') || '').toLowerCase() === email) || (items.length === 1 ? items[0] : null);
})(%s)`, string(emailJSON))

	consecutiveDriveCDPErrors := 0
	for {
		if err := driveCtx.Err(); err != nil {
			return fmt.Errorf("等待 Drive OAuth 弹窗完成超时: %w", err)
		}
		targets, err := listCDPTargets(driveCtx, httpClient, debugPort)
		if err != nil {
			consecutiveDriveCDPErrors++
			if (!detached && exited.Load()) || (detached && consecutiveDriveCDPErrors >= 3) {
				return errors.New("浏览器窗口已关闭")
			}
			select {
			case <-driveCtx.Done():
				return driveCtx.Err()
			case <-time.After(450 * time.Millisecond):
				continue
			}
		}
		consecutiveDriveCDPErrors = 0
		if !detached && exited.Load() {
			detached = true
		}
		var currentPopup *cdpPageTarget
		for i := range targets {
			if targets[i].ID == popupTarget.ID {
				currentPopup = &targets[i]
				break
			}
		}
		if currentPopup == nil {
			// 弹窗已关闭，Drive OAuth 授权完成
			break
		}
		if currentPopup.WebSocketDebuggerURL != "" {
			sessions.ensureStealth(driveCtx, currentPopup.WebSocketDebuggerURL)
			step, _ := sessions.evalString(driveCtx, currentPopup.WebSocketDebuggerURL, fmt.Sprintf(
				`(() => (%s) ? 'approve' : (%s) ? 'account' : '')()`,
				driveApproveButtonExpr,
				accountSelectExpr,
			))
			switch step {
			case "approve":
				_ = sessions.clickElement(driveCtx, currentPopup.WebSocketDebuggerURL, driveApproveButtonExpr)
			case "account":
				_ = sessions.clickElement(driveCtx, currentPopup.WebSocketDebuggerURL, accountSelectExpr)
			}
		}
		select {
		case <-driveCtx.Done():
			return driveCtx.Err()
		case <-time.After(450 * time.Millisecond):
		}
	}

	// 切回 /prompts/new_chat 并确认 GenerateAccessToken 返回 200
	_, _ = sessions.evalString(driveCtx, mainPageWS, `(() => { window.__aistudio_access_token_status = 0; try { performance.clearResourceTimings(); } catch {} return 'ok'; })()`)
	if err := sessions.navigate(driveCtx, mainPageWS, aiStudioOriginURL+"/prompts/new_chat"); err != nil {
		return err
	}
	verifyDeadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(verifyDeadline) {
		if _, info, err := sessions.inspectAIStudioPage(driveCtx, mainPageWS); err == nil {
			if info.AccessTokenStatus == http.StatusOK {
				return nil
			}
		}
		select {
		case <-driveCtx.Done():
			return driveCtx.Err()
		case <-time.After(350 * time.Millisecond):
		}
	}
	return nil
}

func (p *cdpSessionPool) navigate(ctx context.Context, pageWS string, targetURL string) error {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var out map[string]any
	return p.get(pageWS).call(callCtx, "Page.navigate", map[string]any{"url": targetURL}, &out)
}

func (p *cdpSessionPool) evalString(ctx context.Context, pageWS string, expression string) (string, error) {
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var evalResp struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if err := p.get(pageWS).call(callCtx, "Runtime.evaluate", map[string]any{
		"expression":    expression,
		"returnByValue": true,
	}, &evalResp); err != nil {
		return "", err
	}
	return evalResp.Result.Value, nil
}

func (p *cdpSessionPool) clickElement(ctx context.Context, pageWS string, elementExpr string) error {
	coordExpr := fmt.Sprintf(`(() => {
  const el = %s;
  if (!el) return '';
  try { el.scrollIntoView({block: 'center', inline: 'center', behavior: 'instant'}); } catch {}
  const box = el.getBoundingClientRect();
  if (box.width <= 0 || box.height <= 0) return '';
  return JSON.stringify([box.left + box.width / 2, box.top + box.height / 2]);
})()`, elementExpr)
	encoded, err := p.evalString(ctx, pageWS, coordExpr)
	if err != nil || encoded == "" {
		return errors.New("element not visible")
	}
	var pt [2]float64
	if err := json.Unmarshal([]byte(encoded), &pt); err != nil {
		return err
	}
	x, y := math.Round(pt[0]), math.Round(pt[1])

	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	s := p.get(pageWS)
	s.mu.Lock()
	defer s.mu.Unlock()
	var out map[string]any
	_ = s.callLocked(callCtx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseMoved",
		"x":    x,
		"y":    y,
	}, &out)
	_ = s.callLocked(callCtx, "Input.dispatchMouseEvent", map[string]any{
		"type":       "mousePressed",
		"x":          x,
		"y":          y,
		"button":     "left",
		"clickCount": 1,
	}, &out)
	return s.callLocked(callCtx, "Input.dispatchMouseEvent", map[string]any{
		"type":       "mouseReleased",
		"x":          x,
		"y":          y,
		"button":     "left",
		"clickCount": 1,
	}, &out)
}

func cdpCall(ctx context.Context, conn *websocket.Conn, id int, method string, params any, result any) error {
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetWriteDeadline(deadline)
		_ = conn.SetReadDeadline(deadline)
		defer func() {
			_ = conn.SetWriteDeadline(time.Time{})
			_ = conn.SetReadDeadline(time.Time{})
		}()
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	stopCalled := false
	defer func() {
		if !stopCalled {
			stop()
		}
	}()
	msg := map[string]any{
		"id":     id,
		"method": method,
	}
	if params != nil {
		msg["params"] = params
	}
	if err := conn.WriteJSON(msg); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	for {
		var resp struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := conn.ReadJSON(&resp); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if resp.ID != id {
			continue
		}
		if resp.Error != nil {
			return errors.New(resp.Error.Message)
		}
		stopCalled = true
		if !stop() && ctx.Err() != nil {
			return ctx.Err()
		}
		if result != nil && len(resp.Result) > 0 {
			return json.Unmarshal(resp.Result, result)
		}
		return nil
	}
}
