package camoufoxnative

import (
	"bufio"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/proxydial"
	"github.com/gofrs/flock"
)

const (
	aiStudioOrigin            = "https://aistudio.google.com"
	browserProcessCloseTimeout = 5 * time.Second
	browserExitWait           = 5 * time.Second
	windowsScrollbarStyle     = 4
	windowsAudioChannels      = 2
	windowsAudioSampleRate    = 48000
	browserOutputLines        = 20
)

var (
	bidiEndpointPattern = regexp.MustCompile(`ws://[^\s]+`)
	pageScriptMessage   = regexp.MustCompile(`^JavaScript (warning|error): https?://`)
	missingLibrary      = regexp.MustCompile(`([^\s:]+\.so[^\s:]*): cannot open shared object file`)
)

// LaunchError 表示 Camoufox 进程在进入交互登录之前就启动失败（如缺运行库、版本不兼容、BiDi 握手失败等）
// 调用方据此区分“浏览器启动失败（auto 模式下可安全回退 Chrome）”与“用户主动关闭窗口 / 取消 / 超时”
type LaunchError struct {
	Err error
}

func (e *LaunchError) Error() string {
	if e == nil || e.Err == nil {
		return "Camoufox 启动失败"
	}
	return e.Err.Error()
}

func (e *LaunchError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// windowsBehaviourPrefs 是 Firefox Windows 与非 Windows 构建默认不同且可被页面观测的行为偏好
var windowsBehaviourPrefs = map[string]any{
	"layout.word_select.eat_space_to_next_word":              true,
	"general.autoScroll":                                     true,
	"middlemouse.paste":                                      false,
	"middlemouse.scrollbarPosition":                          false,
	"full-screen-api.transition-duration.enter":              "200 200",
	"full-screen-api.transition-duration.leave":              "200 200",
	"ui.scrollToClick":                                       0,
	"slider.snapMultiplier":                                  6,
	"layout.scrollbars.click_and_hold_track.continue_to_end": false,
}

type browserProcess struct {
	command *exec.Cmd
	done    chan struct{}
	profile string
	lock    *flock.Flock
	tree    browserTree
	output  *browserOutput
	drained chan struct{}
	mu      sync.Mutex
	stopping bool
	exited   bool
	closed   bool
}

type browserExited struct {
	code   string
	clean  bool
	output string
}

func (exited *browserExited) Error() string {
	if exited.output == "" {
		return fmt.Sprintf("Camoufox 已退出，退出码 %s", exited.code)
	}
	return fmt.Sprintf("Camoufox 已退出，退出码 %s，最近的输出：\n%s", exited.code, exited.output)
}

func (process *browserProcess) exitFailure(wait time.Duration) error {
	if process == nil {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-process.done:
	case <-timer.C:
		return nil
	}
	process.mu.Lock()
	stopping := process.stopping
	process.mu.Unlock()
	state := process.command.ProcessState
	if stopping || state == nil {
		return nil
	}
	select {
	case <-process.drained:
	case <-timer.C:
	}
	return &browserExited{code: exitCodeText(state), clean: state.ExitCode() == 0, output: process.output.text()}
}

func exitCodeText(state *os.ProcessState) string {
	if state == nil {
		return "unknown"
	}
	code := state.ExitCode()
	switch {
	case code < 0:
		return state.String()
	case runtime.GOOS == "windows":
		return fmt.Sprintf("0x%08X", uint32(code))
	default:
		return strconv.Itoa(code)
	}
}

// buildLoginLaunchConfig 在内存副本上构造传给 Camoufox 的 CAMOU_CONFIG，不回写持久化指纹文件：
// - 若本机 Camoufox 主版本与内置 159 不同，仅对齐本次登录副本的 User-Agent，保持真实 TLS/JS 引擎与 UA 一致
// - 非 Windows 宿主机且未检测到随包 Windows 字体分包时，移除强制 Windows 字体列表，避免官方 daijro/camoufox 出现缺字/方块
func buildLoginLaunchConfig(base map[string]any, prof *AccountProfile, build BuildInfo, hostOS string) map[string]any {
	config := maps.Clone(base)
	if config == nil {
		config = make(map[string]any)
	}
	if build.FirefoxMajor > 0 && build.FirefoxMajor != camoufoxFirefoxMajor {
		version := fmt.Sprintf("%d.0", build.FirefoxMajor)
		for _, key := range []string{"navigator.userAgent", "headers.User-Agent"} {
			if ua, ok := config[key].(string); ok && ua != "" {
				config[key] = replaceFirefoxVersion(ua, version)
			}
		}
	}
	config["voices:blockIfNotDefined"] = true
	if _, ok := config["navigator.maxTouchPoints"]; !ok {
		config["navigator.maxTouchPoints"] = 0
	}
	if hostOS != "windows" {
		config["AudioContext:maxChannelCount"] = windowsAudioChannels
		config["AudioContext:sampleRate"] = windowsAudioSampleRate
		if build.HasWindowsFonts {
			fonts := fontList(config["fonts"])
			if len(fonts) > 0 {
				config["fonts"] = slices.Concat(fonts, windowsFontAliases(fonts))
			}
		} else {
			delete(config, "fonts")
		}
		if outer, ok := integer(config, "window.outerHeight"); ok && config["window.innerHeight"] == nil {
			config["window.innerHeight"] = outer - windowsChromeHeight
		}
	}
	prepareAccountLaunchConfig(config, false)
	if prof != nil {
		applyAccountProfileLaunchConfig(config, *prof)
	}
	// 按目标 Camoufox 二进制的 properties.json 过滤该版本不支持或已移除的键，兼容 135/142/152/158/159+ 任意本机版本
	if build.Path != "" {
		config = filterConfigForBinary(build.Path, config)
	}
	return config
}

// filterConfigForBinary 读取目标 Camoufox 的 properties.json，过滤该构建不支持或已标记 removed 的键（仅作用于本次启动内存副本）
func filterConfigForBinary(execPath string, cfg map[string]any) map[string]any {
	supported := loadSupportedProperties(execPath)
	if len(supported) == 0 {
		return cfg
	}
	for key := range cfg {
		if !supported[key] {
			delete(cfg, key)
		}
	}
	return cfg
}

func loadSupportedProperties(execPath string) map[string]bool {
	target := strings.TrimSpace(execPath)
	if target == "" {
		return nil
	}
	if resolved, err := filepath.EvalSymlinks(target); err == nil && resolved != "" {
		target = resolved
	}
	for _, rdir := range camoufoxResourceDirs(target) {
		raw, err := os.ReadFile(filepath.Join(rdir, "properties.json"))
		if err != nil {
			continue
		}
		var entries []struct {
			Property string `json:"property"`
			Removed  string `json:"removed"`
		}
		if err := json.Unmarshal(raw, &entries); err != nil || len(entries) == 0 {
			continue
		}
		out := make(map[string]bool, len(entries))
		for _, entry := range entries {
			if entry.Property != "" && strings.TrimSpace(entry.Removed) == "" {
				out[entry.Property] = true
			}
		}
		return out
	}
	return nil
}

// buildLoginPreferences 构造隔离登录用 user.js 首选项（只读外部 Camoufox，不注入 Worker 专用无头/跳过绘制偏好）
func buildLoginPreferences(proxyValue, bypass string, config map[string]any, prof *AccountProfile, build BuildInfo, hostOS string) (map[string]any, error) {
	prefs, err := firefoxPreferences(proxyValue, bypass)
	if err != nil {
		return nil, err
	}
	// 将 UI 语言包收敛至 Camoufox 内置语种，避免 en-SG/en-GB/nl-NL 等出口区域在启动时阻塞 BiDi session.new
	if locale, _ := config["navigator.language"].(string); strings.TrimSpace(locale) != "" {
		prefs["intl.locale.requested"] = packagedUILocale(locale)
	} else {
		prefs["intl.locale.requested"] = "en-US"
	}
	if dpr, ok := number(config["window.devicePixelRatio"]); ok && dpr > 0 {
		prefs["layout.css.devPixelsPerPx"] = strconv.FormatFloat(dpr, 'f', -1, 64)
	}
	if prof != nil {
		switch prof.ColorScheme {
		case "dark":
			prefs["layout.css.prefers-color-scheme.content-override"] = 0
		case "light":
			prefs["layout.css.prefers-color-scheme.content-override"] = 1
		}
		if prof.BookmarksToolbar {
			prefs["browser.toolbars.bookmarks.visibility"] = "always"
		}
	}
	if hostOS != "windows" {
		prefs["widget.non-native-theme.scrollbar.style"] = windowsScrollbarStyle
		prefs["ui.prefersReducedMotion"] = 0
		maps.Copy(prefs, windowsBehaviourPrefs)
		if build.HasWindowsFonts {
			maps.Copy(prefs, windowsFontData().Prefs)
		}
	}
	prefs["webgl.allow-in-parent"] = true
	if hostOS == "darwin" {
		prefs["gfx.font_loader.delay"] = 0
		if build.HasWindowsFonts {
			prefs["layers.gpu-process.enabled"] = false
		}
	}
	return prefs, nil
}

func launchLoginBrowser(ctx context.Context, options Options, config map[string]any, prof *AccountProfile, build BuildInfo) (*browserProcess, string, error) {
	if _, err := os.Stat(options.ExecutablePath); err != nil {
		return nil, "", &LaunchError{Err: fmt.Errorf("Camoufox 不可用: %w", err)}
	}
	launchConfig := buildLoginLaunchConfig(config, prof, build, runtime.GOOS)
	environment, err := camoufoxEnvironment(launchConfig)
	if err != nil {
		return nil, "", &LaunchError{Err: err}
	}
	profile, profileLock, err := createProfile()
	if err != nil {
		return nil, "", &LaunchError{Err: err}
	}
	relay, proxyValue, err := browserProxy(options.Proxy)
	if err != nil {
		_ = removeProfile(profile, profileLock)
		return nil, "", &LaunchError{Err: err}
	}
	launched := false
	defer func() {
		if relay != nil && !launched {
			_ = relay.Close()
		}
	}()
	prefs, err := buildLoginPreferences(proxyValue, options.ProxyBypass, launchConfig, prof, build, runtime.GOOS)
	if err != nil {
		_ = removeProfile(profile, profileLock)
		return nil, "", &LaunchError{Err: err}
	}
	// Linux 且本机 Camoufox 携带随包 Windows 字体配置时，在隔离临时 profile 内生成只读 fontconfig，绝不修改外部安装目录
	if runtime.GOOS == "linux" && build.HasWindowsFonts {
		if fontconfig, fcErr := windowsFontconfig(options.ExecutablePath, profile); fcErr == nil && fontconfig != "" {
			environment = append(environment, "FONTCONFIG_FILE="+fontconfig)
		}
	}
	if err := writeUserJS(profile, prefs); err != nil {
		_ = removeProfile(profile, profileLock)
		return nil, "", &LaunchError{Err: err}
	}
	environment = append(environment, "TMP="+profile, "TEMP="+profile, "TMPDIR="+profile)

	arguments := []string{"--remote-debugging-port=0", "-no-remote", "-wait-for-browser", "-profile", profile}
	command := exec.Command(options.ExecutablePath, arguments...)
	command.Env = environment
	configureBrowserProcess(command, false)

	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		_ = removeProfile(profile, profileLock)
		return nil, "", &LaunchError{Err: err}
	}
	stderr, stderrWriter, err := os.Pipe()
	if err != nil {
		_ = stdout.Close()
		_ = stdoutWriter.Close()
		_ = removeProfile(profile, profileLock)
		return nil, "", &LaunchError{Err: err}
	}
	command.Stdout, command.Stderr = stdoutWriter, stderrWriter
	err = command.Start()
	_ = stdoutWriter.Close()
	_ = stderrWriter.Close()
	if err != nil {
		_ = stdout.Close()
		_ = stderr.Close()
		_ = removeProfile(profile, profileLock)
		return nil, "", &LaunchError{Err: fmt.Errorf("启动 Camoufox: %w", err)}
	}
	tree, err := attachBrowserProcess(command)
	if err != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		_ = stdout.Close()
		_ = stderr.Close()
		_ = removeProfile(profile, profileLock)
		return nil, "", &LaunchError{Err: fmt.Errorf("绑定 Camoufox 进程: %w", err)}
	}

	process := &browserProcess{
		command: command,
		done:    make(chan struct{}),
		profile: profile,
		lock:    profileLock,
		tree:    tree,
		output:  &browserOutput{},
		drained: make(chan struct{}),
	}
	launched = true
	go func() {
		_ = command.Wait()
		if relay != nil {
			_ = relay.Close()
		}
		close(process.done)
	}()

	endpoints := make(chan string, 2)
	output := process.output
	var scanned sync.WaitGroup
	for _, reader := range []*os.File{stdout, stderr} {
		r := reader
		scanned.Add(1)
		go func() {
			defer scanned.Done()
			scanBrowserOutput(r, options.Log, endpoints, output)
			_ = r.Close()
		}()
	}
	go func() {
		scanned.Wait()
		close(process.drained)
	}()

	timeout := options.ReadyTimeout
	if timeout <= 0 || timeout > 45*time.Second {
		timeout = 45 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case endpoint := <-endpoints:
		return process, normalizeBiDiEndpoint(endpoint), nil
	case <-process.done:
		_ = process.Close()
		select {
		case <-process.drained:
		case <-timer.C:
		case <-ctx.Done():
		}
		return nil, "", &LaunchError{Err: output.exitError(exitCodeText(process.command.ProcessState))}
	case <-timer.C:
		_ = process.Close()
		return nil, "", &LaunchError{Err: fmt.Errorf("等待 Camoufox BiDi 端点超时: %s", timeout)}
	case <-ctx.Done():
		_ = process.Close()
		return nil, "", ctx.Err()
	}
}

func (process *browserProcess) Close() error {
	if process == nil {
		return nil
	}
	process.mu.Lock()
	if process.closed {
		process.mu.Unlock()
		return nil
	}
	process.stopping = true
	process.mu.Unlock()

	termCtx, cancelTerm := context.WithTimeout(context.Background(), browserProcessCloseTimeout)
	var termErr error
	select {
	case <-process.done:
		waitTreeCtx, cancelTree := context.WithTimeout(context.Background(), 2*time.Second)
		termErr = waitBrowserTreeExited(waitTreeCtx, process)
		cancelTree()
	default:
		termErr = terminateBrowserProcess(termCtx, process)
	}
	cancelTerm()
	exited := termErr == nil

	waitCtx, cancelWait := context.WithTimeout(context.Background(), browserProcessCloseTimeout)
	var closeErr error
	if termErr != nil {
		closeErr = termErr
	}
	select {
	case <-process.done:
		exited = true
	case <-waitCtx.Done():
		closeErr = errors.Join(closeErr, fmt.Errorf("等待 Camoufox 进程退出: %w", waitCtx.Err()))
	}
	cancelWait()

	if exited {
		process.mu.Lock()
		process.exited = true
		process.mu.Unlock()
	}
	closeErr = errors.Join(closeErr, removeProfile(process.profile, process.lock))
	if exited {
		process.mu.Lock()
		process.closed = true
		process.mu.Unlock()
		releaseBrowserTree(process.tree)
	}
	return closeErr
}

type browserOutput struct {
	mu    sync.Mutex
	lines []string
}

func (output *browserOutput) text() string {
	output.mu.Lock()
	defer output.mu.Unlock()
	return strings.Join(output.lines, "\n")
}

func (output *browserOutput) add(line string) {
	if pageScriptMessage.MatchString(line) {
		return
	}
	output.mu.Lock()
	defer output.mu.Unlock()
	output.lines = append(output.lines, line)
	if len(output.lines) > browserOutputLines {
		output.lines = output.lines[1:]
	}
}

func (output *browserOutput) exitError(code string) error {
	text := output.text()
	if text == "" {
		return fmt.Errorf("Camoufox 在报告 BiDi 端点前退出，退出码 %s", code)
	}
	reported := missingLibrary.FindAllStringSubmatch(text, -1)
	if len(reported) > 0 {
		libs := make([]string, 0, len(reported))
		for _, match := range reported {
			if !slices.Contains(libs, match[1]) {
				libs = append(libs, match[1])
			}
		}
		return fmt.Errorf("Camoufox 缺少系统运行库 %s（退出码 %s）", strings.Join(libs, ", "), code)
	}
	return fmt.Errorf("Camoufox 在报告 BiDi 端点前退出，退出码 %s，最近的输出：\n%s", code, text)
}

func scanBrowserOutput(reader io.Reader, mirror io.Writer, endpoints chan<- string, output *browserOutput) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		output.add(line)
		if mirror != nil {
			_, _ = fmt.Fprintln(mirror, line)
		}
		if endpoint := bidiEndpointPattern.FindString(line); endpoint != "" {
			select {
			case endpoints <- endpoint:
			default:
			}
		}
	}
}

func normalizeBiDiEndpoint(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err == nil && (parsed.Path == "" || parsed.Path == "/") {
		parsed.Path = "/session"
		return parsed.String()
	}
	return endpoint
}

// windowsFontconfig 在临时 profile 目录内生成只读 fontconfig 配置（兼容新版 fonts/groups.json 与旧版 fonts/windows）
func escapeXMLText(s string) string {
	var buf strings.Builder
	if err := xml.EscapeText(&buf, []byte(s)); err != nil {
		return s
	}
	return buf.String()
}

func windowsFontconfig(executablePath string, profile string) (string, error) {
	if resolved, err := filepath.EvalSymlinks(executablePath); err == nil && resolved != "" {
		executablePath = resolved
	}
	directory := filepath.Dir(executablePath)
	data, err := os.ReadFile(filepath.Join(directory, "fontconfig", "windows", "fonts.conf"))
	if err != nil {
		return "", err
	}
	var dirs strings.Builder
	if groupData, gErr := os.ReadFile(filepath.Join(directory, "fonts", "groups.json")); gErr == nil {
		var groups struct {
			ReadBy map[string][]string `json:"readBy"`
		}
		if err := json.Unmarshal(groupData, &groups); err == nil && len(groups.ReadBy["win"]) > 0 {
			for _, group := range groups.ReadBy["win"] {
				dirs.WriteString("<dir>" + escapeXMLText(filepath.Join(directory, "fonts", group)) + "</dir>")
			}
		}
	}
	if dirs.Len() == 0 {
		winDir := filepath.Join(directory, "fonts", "windows")
		if info, statErr := os.Stat(winDir); statErr == nil && info.IsDir() {
			dirs.WriteString("<dir>" + escapeXMLText(winDir) + "</dir>")
		} else {
			return "", errors.New("未找到 Windows 字体目录")
		}
	}
	content := strings.ReplaceAll(string(data), `<dir prefix="cwd">fonts</dir>`, dirs.String())
	content = strings.ReplaceAll(content, "<const>hintfull</const>", "<const>hintslight</const>")
	var substitutes strings.Builder
	substitutes.WriteString("\t<alias binding=\"same\"><family>fantasy</family><prefer><family>Arial</family></prefer></alias>\n")
	substitutesMap := windowsFontData().Substitutes
	for _, alias := range slices.Sorted(maps.Keys(substitutesMap)) {
		fmt.Fprintf(&substitutes, "\t<match target=\"pattern\"><test qual=\"any\" name=\"family\"><string>%s</string></test><edit name=\"family\" mode=\"assign\" binding=\"same\"><string>%s</string></edit></match>\n", escapeXMLText(alias), escapeXMLText(substitutesMap[alias]))
	}
	content = strings.Replace(content, "</fontconfig>", substitutes.String()+"</fontconfig>", 1)
	path := filepath.Join(profile, "fonts.conf")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// browserProxy 为带账号密码或外层 TLS（https://）的代理启动本机 SOCKS5 中转，返回浏览器使用的无认证代理 URL
func browserProxy(value string) (*proxydial.Relay, string, error) {
	value = strings.TrimSpace(value)
	parsed, err := url.Parse(value)
	if value == "" || err != nil || (parsed.User == nil && !strings.EqualFold(parsed.Scheme, "https")) {
		return nil, value, nil
	}
	relay, err := proxydial.StartRelay(parsed)
	if err != nil {
		return nil, "", err
	}
	return relay, "socks5://" + relay.Addr().String(), nil
}

func firefoxPreferences(proxyValue, bypass string) (map[string]any, error) {
	prefs := map[string]any{
		"remote.active-protocols":              1,
		"remote.prefs.recommended":             false,
		"devtools.chrome.enabled":              false,
		"devtools.debugger.remote-enabled":     false,
		"browser.shell.checkDefaultBrowser":    false,
		"browser.startup.page":                 0,
		"browser.startup.homepage":             "about:blank",
		"webgl.force-enabled":                  true,
		"gfx.blacklist.webgpu":                 4,
		"fission.webContentIsolationStrategy":  1,
		"fission.bfcacheInParent":              true,
		"browser.dom.window.dump.enabled":      false,
		"focusmanager.testmode":                false,
		"geo.provider.testing":                 false,
		"media.sanity-test.disabled":           true,
		"media.gmp-manager.updateEnabled":      false,
		"browser.privateWindowSeparation.enabled": false,
		"browser.shell.customIcon.enabled":        false,
		"browser.taskbar.lists.enabled":           false,
		"browser.startup.preXulSkeletonUI":        false,
		"alerts.useSystemBackend.windows.notificationserver.enabled": false,
		"network.manage-offline-status": false,
	}
	proxyValue = strings.TrimSpace(proxyValue)
	if proxyValue == "" {
		return prefs, nil
	}
	parsed, err := url.Parse(proxyValue)
	if err != nil || parsed.Hostname() == "" {
		return nil, errors.New("Camoufox 代理 URL 无效")
	}
	if parsed.User != nil {
		return nil, errors.New("Camoufox 原生代理暂不接受账号密码")
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil || port <= 0 {
		return nil, errors.New("Camoufox 代理缺少有效端口")
	}
	prefs["network.proxy.type"] = 1
	prefs["network.proxy.no_proxies_on"] = bypass
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
		prefs["network.proxy.http"] = parsed.Hostname()
		prefs["network.proxy.http_port"] = port
		prefs["network.proxy.ssl"] = parsed.Hostname()
		prefs["network.proxy.ssl_port"] = port
		prefs["network.proxy.share_proxy_settings"] = true
	case "socks4", "socks5", "socks5h":
		prefs["network.proxy.socks"] = parsed.Hostname()
		prefs["network.proxy.socks_port"] = port
		if strings.EqualFold(parsed.Scheme, "socks5") || strings.EqualFold(parsed.Scheme, "socks5h") {
			prefs["network.proxy.socks_version"] = 5
			prefs["network.proxy.socks_remote_dns"] = true
		} else {
			prefs["network.proxy.socks_version"] = 4
		}
	default:
		return nil, errors.New("Camoufox 代理协议必须是 http、https、socks4 或 socks5")
	}
	return prefs, nil
}

func writeUserJS(profile string, prefs map[string]any) error {
	keys := make([]string, 0, len(prefs))
	for key := range prefs {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var builder strings.Builder
	for _, key := range keys {
		value, err := firefoxPrefLiteral(prefs[key])
		if err != nil {
			return fmt.Errorf("Firefox pref %s: %w", key, err)
		}
		builder.WriteString("user_pref(")
		builder.WriteString(strconv.Quote(key))
		builder.WriteString(", ")
		builder.WriteString(value)
		builder.WriteString(");\n")
	}
	if err := os.WriteFile(filepath.Join(profile, "user.js"), []byte(builder.String()), 0o600); err != nil {
		return fmt.Errorf("写入 Camoufox profile: %w", err)
	}
	return nil
}

func firefoxPrefLiteral(value any) (string, error) {
	switch typed := value.(type) {
	case string:
		return strconv.Quote(typed), nil
	case bool:
		return strconv.FormatBool(typed), nil
	case int:
		return strconv.Itoa(typed), nil
	default:
		return "", fmt.Errorf("不支持 %T", value)
	}
}
