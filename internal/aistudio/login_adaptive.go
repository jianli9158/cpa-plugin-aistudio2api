package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

const (
	LoginBrowserAuto     = camoufoxnative.LoginBrowserAuto
	LoginBrowserCamoufox = camoufoxnative.LoginBrowserCamoufox
	LoginBrowserChrome   = camoufoxnative.LoginBrowserChrome
)

// NormalizeLoginBrowser 将 login_browser 配置归一化为 auto / camoufox / chrome
func NormalizeLoginBrowser(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case LoginBrowserCamoufox:
		return LoginBrowserCamoufox
	case LoginBrowserChrome:
		return LoginBrowserChrome
	default:
		return LoginBrowserAuto
	}
}

// LoginBrowserStatus 描述当前登录浏览器策略以及本机 Camoufox / Chrome 的实时探测结果
type LoginBrowserStatus struct {
	Mode                string `json:"login_browser_mode"`
	ActiveBrowser       string `json:"active_login_browser"`
	CamoufoxAvailable   bool   `json:"camoufox_available"`
	CamoufoxBinary      string `json:"camoufox_binary"`
	CamoufoxVersion     string `json:"camoufox_version,omitempty"`
	CamoufoxSource      string `json:"camoufox_source,omitempty"`
	CamoufoxBuiltin     bool   `json:"camoufox_builtin,omitempty"`
	CamoufoxSameMajor   bool   `json:"camoufox_same_major,omitempty"`
	CamoufoxBiDiStealth bool   `json:"camoufox_bidi_stealth,omitempty"`
	CamoufoxHasWinFonts bool   `json:"camoufox_has_windows_fonts,omitempty"`
	CamoufoxWarning     string `json:"camoufox_warning,omitempty"`
	CamoufoxError       string `json:"camoufox_error,omitempty"`
	ChromeAvailable     bool   `json:"chrome_available"`
	ChromeBinary        string `json:"chrome_binary"`
}

// ResolveLoginBrowserStatus 探测本机 Camoufox 与 Chrome 并按 mode 计算当前实际生效的登录浏览器
func ResolveLoginBrowserStatus(mode string, explicitCamoufoxPath string, extraDirs []string, useCache bool) LoginBrowserStatus {
	normalizedMode := NormalizeLoginBrowser(mode)
	status := LoginBrowserStatus{
		Mode: normalizedMode,
	}
	detectOpts := camoufoxnative.DetectOptions{
		ExplicitPath: strings.TrimSpace(explicitCamoufoxPath),
		ExtraDirs:    extraDirs,
	}
	var catalog camoufoxnative.LocalCatalog
	if useCache {
		catalog = camoufoxnative.DetectLocalInstallationsCached(detectOpts)
	} else {
		catalog = camoufoxnative.DetectLocalInstallations(detectOpts)
	}
	status.CamoufoxError = catalog.ExplicitError
	if len(catalog.Installations) > 0 {
		best := catalog.Installations[0]
		status.CamoufoxAvailable = true
		status.CamoufoxBinary = best.Path
		status.CamoufoxVersion = best.Version
		status.CamoufoxSource = best.Source
		status.CamoufoxBuiltin = best.Builtin
		status.CamoufoxSameMajor = best.SameMajor
		status.CamoufoxBiDiStealth = best.BiDiStealth
		status.CamoufoxHasWinFonts = best.HasWindowsFonts
		status.CamoufoxWarning = best.Warning
	}
	if chromeBin, err := FindLocalChromeBinary(); err == nil && chromeBin != "" {
		status.ChromeAvailable = true
		status.ChromeBinary = chromeBin
	}
	switch normalizedMode {
	case LoginBrowserChrome:
		if status.ChromeAvailable {
			status.ActiveBrowser = LoginBrowserChrome
		}
	case LoginBrowserCamoufox:
		if status.CamoufoxAvailable {
			status.ActiveBrowser = LoginBrowserCamoufox
		}
	default:
		if status.CamoufoxAvailable {
			status.ActiveBrowser = LoginBrowserCamoufox
		} else if status.ChromeAvailable {
			status.ActiveBrowser = LoginBrowserChrome
		}
	}
	return status
}

// AdaptiveLoginOptions 配置自适应隔离登录驱动（Camoufox 优先、无 Camoufox 或启动失败时回退本机 Chrome）
type AdaptiveLoginOptions struct {
	Mode         string
	CamoufoxPath string
	ExtraDirs    []string
	ChromePath   string
	Timeout      time.Duration
	Log          func(level string, message string, attrs ...any)
}

// AdaptiveLoginDriver 按策略优先使用本机已安装的 Camoufox 执行每账户环境特征隔离登录，缺失或启动失败时在 auto 模式下自动回退至本机 Chrome
type AdaptiveLoginDriver struct {
	mu           sync.RWMutex
	mode         string
	camoufoxPath string
	extraDirs    []string
	chromePath   string
	timeout      time.Duration
	logf         func(level string, message string, attrs ...any)

	// 以下钩子供单元测试注入，生产环境使用默认实现
	detectCamoufox func(camoufoxnative.DetectOptions) (camoufoxnative.LocalInstallation, bool, error)
	camoufoxLogin  func(context.Context, camoufoxnative.LoginOptions) (camoufoxnative.LoginResult, error)
	camoufoxVerify func(context.Context, camoufoxnative.VerifyOptions) (bool, error)
	chromeDriver   IsolatedLoginDriver
	chromeVerifier AccountVerifyDriver
	resolveEmail   func(context.Context, *StorageState, string) (string, error)
}

var _ IsolatedLoginDriver = (*AdaptiveLoginDriver)(nil)
var _ AccountVerifyDriver = (*AdaptiveLoginDriver)(nil)

// NewAdaptiveLoginDriver 创建 Camoufox 优先 + Chrome 回退登录驱动
func NewAdaptiveLoginDriver(opts AdaptiveLoginOptions) (*AdaptiveLoginDriver, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	chrome, err := NewNativeLoginDriver(opts.ChromePath, timeout)
	if err != nil {
		return nil, err
	}
	return &AdaptiveLoginDriver{
		mode:           NormalizeLoginBrowser(opts.Mode),
		camoufoxPath:   strings.TrimSpace(opts.CamoufoxPath),
		extraDirs:      slices.Clone(opts.ExtraDirs),
		chromePath:     strings.TrimSpace(opts.ChromePath),
		timeout:        timeout,
		logf:           opts.Log,
		detectCamoufox: camoufoxnative.FindBestLocal,
		camoufoxLogin:  camoufoxnative.Login,
		camoufoxVerify: camoufoxnative.Verify,
		chromeDriver:   chrome,
		chromeVerifier: chrome,
		resolveEmail:   resolveEmailViaHTTP,
	}, nil
}

// UpdateConfig 在插件热重载时动态更新登录浏览器策略与 Camoufox 路径，同时失效探测缓存
func (d *AdaptiveLoginDriver) UpdateConfig(mode string, camoufoxPath string, extraDirs []string) {
	d.mu.Lock()
	d.mode = NormalizeLoginBrowser(mode)
	d.camoufoxPath = strings.TrimSpace(camoufoxPath)
	if extraDirs != nil {
		d.extraDirs = slices.Clone(extraDirs)
	}
	d.mu.Unlock()
	camoufoxnative.InvalidateDetectionCache()
}

// Status 返回当前策略与本机浏览器探测状态
func (d *AdaptiveLoginDriver) Status(useCache bool) LoginBrowserStatus {
	d.mu.RLock()
	mode := d.mode
	camoufoxPath := d.camoufoxPath
	extraDirs := slices.Clone(d.extraDirs)
	d.mu.RUnlock()
	return ResolveLoginBrowserStatus(mode, camoufoxPath, extraDirs, useCache)
}

func (d *AdaptiveLoginDriver) log(level string, message string, attrs ...any) {
	d.mu.RLock()
	fn := d.logf
	d.mu.RUnlock()
	if fn != nil {
		fn(level, message, attrs...)
	}
}

// Login 按当前模式执行隔离浏览器登录：
// - chrome: 直接使用本机 Chrome 独立窗口
// - camoufox: 强制使用本机 Camoufox，不可用或启动失败时直接报错，不静默回退 Chrome
// - auto（默认）: 优先使用本机 Camoufox；仅当未检测到 Camoufox 或 Camoufox 启动阶段失败（*camoufoxnative.LaunchError）时自动回退 Chrome，用户主动关闭窗口/取消/超时不回退
func (d *AdaptiveLoginDriver) Login(ctx context.Context, request IsolatedLoginRequest) (IsolatedLoginResult, error) {
	d.mu.RLock()
	mode := d.mode
	camoufoxPath := d.camoufoxPath
	extraDirs := slices.Clone(d.extraDirs)
	timeout := d.timeout
	chrome := d.chromeDriver
	detect := d.detectCamoufox
	loginFox := d.camoufoxLogin
	resolveEmail := d.resolveEmail
	d.mu.RUnlock()

	if mode == LoginBrowserChrome {
		d.log("INFO", "按配置使用本机 Chrome 独立窗口登录", "login_browser", mode)
		return chrome.Login(ctx, request)
	}

	install, found, detectErr := detect(camoufoxnative.DetectOptions{
		ExplicitPath: camoufoxPath,
		ExtraDirs:    extraDirs,
	})
	if !found {
		if mode == LoginBrowserCamoufox {
			if detectErr != nil {
				return IsolatedLoginResult{}, fmt.Errorf("已强制使用 Camoufox 登录但路径不可用: %w", detectErr)
			}
			return IsolatedLoginResult{}, errors.New("未检测到本机已安装的 Camoufox（本插件遵循官方商店规范不会自动下载）；请自行安装 Camoufox、在配置中指定 camoufox_path，或将 login_browser 改为 auto / chrome")
		}
		if detectErr != nil {
			d.log("WARN", "指定的 Camoufox 不可用，回退至本机 Chrome 独立窗口登录", "error", detectErr)
		} else {
			d.log("INFO", "本机未检测到 Camoufox，回退至本机 Chrome 独立窗口登录")
		}
		return chrome.Login(ctx, request)
	}

	var stateJSON []byte
	if request.ReuseSession && (len(request.StorageState.Cookies) > 0 || len(request.StorageState.Origins) > 0) {
		if encoded, mErr := json.Marshal(request.StorageState); mErr == nil {
			stateJSON = encoded
		}
	}
	loginMsg := "检测到本机 Camoufox，启用账户指纹隔离登录"
	if request.ReuseSession {
		loginMsg = "检测到本机 Camoufox，复用账户持久化指纹与登录信息进行隔离重登"
	}
	d.log("INFO", loginMsg,
		"path", install.Path,
		"version", install.Version,
		"source", install.Source,
		"same_major", install.SameMajor,
		"bidi_stealth", install.BiDiStealth,
		"windows_fonts", install.HasWindowsFonts,
		"reuse_session", request.ReuseSession,
		"reuse_cookies", len(request.StorageState.Cookies),
	)
	if install.Warning != "" {
		d.log("WARN", "本机 Camoufox 兼容性提示", "warning", install.Warning)
	}

	foxResult, err := loginFox(ctx, camoufoxnative.LoginOptions{
		ExecutablePath:   install.Path,
		Build:            install.BuildInfo,
		Directory:        request.Directory,
		Email:            request.Email,
		AuthUser:         request.AuthUser,
		StorageStateJSON: stateJSON,
		ReuseSession:     request.ReuseSession,
		Locale:           request.Locale,
		Timezone:         request.Timezone,
		Proxy:            request.Proxy,
		Timeout:          timeout,
	})
	if err != nil {
		var launchErr *camoufoxnative.LaunchError
		if mode == LoginBrowserAuto && errors.As(err, &launchErr) && ctx.Err() == nil {
			d.log("WARN", "本机 Camoufox 启动失败，自动回退至本机 Chrome 独立窗口登录", "path", install.Path, "error", err)
			return chrome.Login(ctx, request)
		}
		return IsolatedLoginResult{}, err
	}

	var state StorageState
	if err := json.Unmarshal(foxResult.StorageStateJSON, &state); err != nil {
		return IsolatedLoginResult{}, fmt.Errorf("解析 Camoufox 导出的 storage state: %w", err)
	}
	if err := state.Validate(); err != nil {
		return IsolatedLoginResult{}, err
	}
	email := strings.ToLower(strings.TrimSpace(foxResult.Email))
	if email == "" || !strings.Contains(email, "@") {
		if resolveEmail != nil {
			if resolved, rErr := resolveEmail(ctx, &state, request.Proxy); rErr == nil && strings.Contains(resolved, "@") {
				email = strings.ToLower(strings.TrimSpace(resolved))
			}
		}
	}
	if email == "" || !strings.Contains(email, "@") {
		return IsolatedLoginResult{}, errors.New("Camoufox 登录完成但未能识别 Google 账号邮箱")
	}
	state.SetAuthExtension(AuthExtension{
		Source: AuthSource{
			Browser: "camoufox",
			Email:   email,
		},
	})
	res := IsolatedLoginResult{
		StorageState: state,
		Email:        email,
		PageURL:      foxResult.PageURL,
		VerifiedAt:   foxResult.VerifiedAt,
		DriveError:   foxResult.DriveError,
		CloseError:   foxResult.CloseError,
	}
	if request.OnLoggedIn != nil {
		if err := request.OnLoggedIn(ctx, res); err != nil {
			return IsolatedLoginResult{}, err
		}
		res.Saved = true
	}
	return res, nil
}

// Verify 按当前模式使用同一份账户指纹、代理与 Cookie 打开 AI Studio 验证页（verify-account）并自动核对，
// Camoufox 优先；auto 模式下未找到 Camoufox 或 Camoufox 启动失败时自动回退 Chrome
func (d *AdaptiveLoginDriver) Verify(ctx context.Context, request AccountVerifyRequest) (bool, error) {
	d.mu.RLock()
	mode := d.mode
	camoufoxPath := d.camoufoxPath
	extraDirs := slices.Clone(d.extraDirs)
	chrome := d.chromeVerifier
	detect := d.detectCamoufox
	verifyFox := d.camoufoxVerify
	d.mu.RUnlock()

	if mode == LoginBrowserChrome {
		d.log("INFO", "按配置使用本机 Chrome 独立窗口打开账户验证页", "login_browser", mode)
		return chrome.Verify(ctx, request)
	}

	install, found, detectErr := detect(camoufoxnative.DetectOptions{
		ExplicitPath: camoufoxPath,
		ExtraDirs:    extraDirs,
	})
	if !found {
		if mode == LoginBrowserCamoufox {
			if detectErr != nil {
				return true, fmt.Errorf("已强制使用 Camoufox 验证但路径不可用: %w", detectErr)
			}
			return true, errors.New("未检测到本机已安装的 Camoufox（本插件遵循官方商店规范不会自动下载）；请自行安装 Camoufox、在配置中指定 camoufox_path，或将 login_browser 改为 auto / chrome")
		}
		if detectErr != nil {
			d.log("WARN", "指定的 Camoufox 不可用，回退至本机 Chrome 独立窗口打开账户验证页", "error", detectErr)
		} else {
			d.log("INFO", "本机未检测到 Camoufox，回退至本机 Chrome 独立窗口打开账户验证页")
		}
		return chrome.Verify(ctx, request)
	}

	encoded, err := json.Marshal(request.StorageState)
	if err != nil {
		return true, fmt.Errorf("编码账户认证状态: %w", err)
	}
	d.log("INFO", "使用本机 Camoufox 复用账户持久化指纹打开官网验证页",
		"path", install.Path,
		"version", install.Version,
		"source", install.Source,
	)

	opts := camoufoxnative.VerifyOptions{
		ExecutablePath:   install.Path,
		Build:            install.BuildInfo,
		Directory:        request.Directory,
		StorageStateJSON: encoded,
		AuthUser:         request.AuthUser,
		Locale:           request.Locale,
		Timezone:         request.Timezone,
		Proxy:            request.Proxy,
		Timeout:          15 * time.Minute,
		OnVerifyStep:     request.OnVerifyStep,
		PollInterval:     request.PollInterval,
	}
	if request.CheckVerification != nil {
		opts.CheckVerification = func(callbackCtx context.Context, raw []byte) (bool, error) {
			var state StorageState
			if len(raw) > 0 {
				if uErr := json.Unmarshal(raw, &state); uErr != nil {
					return true, fmt.Errorf("解析验证状态: %w", uErr)
				}
			}
			return request.CheckVerification(callbackCtx, state)
		}
	}

	pending, err := verifyFox(ctx, opts)
	if err != nil {
		var launchErr *camoufoxnative.LaunchError
		if mode == LoginBrowserAuto && errors.As(err, &launchErr) && ctx.Err() == nil {
			d.log("WARN", "本机 Camoufox 验证窗口启动失败，自动回退至本机 Chrome", "path", install.Path, "error", err)
			return chrome.Verify(ctx, request)
		}
		return true, err
	}
	return pending, nil
}
