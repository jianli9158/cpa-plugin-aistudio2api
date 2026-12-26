package camoufoxnative

import (
	"archive/zip"
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// BuiltinRelease 是与内置 SpiderMonkey 159 指纹对齐的参考 Camoufox 版本标签
	BuiltinRelease = "159.0-beta.44-stealth.2"

	LoginBrowserAuto     = "auto"
	LoginBrowserCamoufox = "camoufox"
	LoginBrowserChrome   = "chrome"
)

// BuildInfo 描述本机检测到的 Camoufox 可执行文件版本、字体包与能力信息（只读探测，不触发任何下载）
type BuildInfo struct {
	Path            string `json:"path"`
	Version         string `json:"version"`
	BuildID         string `json:"build_id,omitempty"`
	FirefoxMajor    int    `json:"firefox_major"`
	Builtin         bool   `json:"builtin"`
	SameMajor       bool   `json:"same_major"`
	BiDiStealth     bool   `json:"bidi_stealth"`
	HasWindowsFonts bool   `json:"has_windows_fonts"`
	Warning         string `json:"warning,omitempty"`
}

// LocalInstallation 是本机发现的一个可用 Camoufox 安装项
type LocalInstallation struct {
	BuildInfo
	Dir    string `json:"dir"`
	Source string `json:"source"`
}

// LocalCatalog 汇总本机扫描到的所有 Camoufox 安装
type LocalCatalog struct {
	BuiltinVersion string              `json:"builtin_version"`
	FirefoxMajor   int                 `json:"firefox_major"`
	Installations  []LocalInstallation `json:"installations"`
	ExplicitError  string              `json:"explicit_error,omitempty"`
}

// DetectOptions 控制本地 Camoufox 只读扫描路径
type DetectOptions struct {
	// ExplicitPath 来自插件配置 camoufox_path（文件、安装目录或 macOS .app）
	ExplicitPath string
	// ExtraDirs 附加扫描目录（如插件 data_dir 下的 camoufox / runtime/camoufox）
	ExtraDirs []string
}

// HasDisplay 判断当前宿主机是否具备可见图形桌面环境（Linux 需 DISPLAY 或 WAYLAND_DISPLAY）
func HasDisplay() bool {
	return runtime.GOOS != "linux" || os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
}

// NormalizeReleaseVersion 去掉版本标签空白与前导 v，返回裸版本号
func NormalizeReleaseVersion(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	return strings.TrimPrefix(strings.TrimPrefix(trimmed, "v"), "V")
}

// ParseFirefoxMajor 从 Camoufox 版本号前缀解析 Firefox 主版本号
func ParseFirefoxMajor(version string) (int, bool) {
	bare := NormalizeReleaseVersion(version)
	if bare == "" {
		return 0, false
	}
	end := 0
	for end < len(bare) && bare[end] >= '0' && bare[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	major, err := strconv.Atoi(bare[:end])
	if err != nil || major <= 0 {
		return 0, false
	}
	return major, true
}

// ValidateExecutablePath 校验显式或自动探测到的 Camoufox 路径（支持可执行文件、安装目录或 macOS .app）
func ValidateExecutablePath(raw string) (string, BuildInfo, error) {
	return validateExecutablePathForOS(raw, runtime.GOOS, true)
}

func expandHomePath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if trimmed == "~" {
				return home
			}
			return filepath.Join(home, trimmed[2:])
		}
	}
	return trimmed
}

func validateExecutablePathForOS(raw string, hostOS string, allowAnyName bool) (string, BuildInfo, error) {
	trimmed := expandHomePath(raw)
	if trimmed == "" {
		return "", BuildInfo{}, errors.New("Camoufox 路径为空")
	}
	absolute, err := filepath.Abs(trimmed)
	if err != nil {
		return "", BuildInfo{}, fmt.Errorf("解析 Camoufox 路径: %w", err)
	}
	info, err := os.Stat(absolute)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", BuildInfo{}, fmt.Errorf("Camoufox 路径不存在: %s", absolute)
		}
		return "", BuildInfo{}, fmt.Errorf("读取 Camoufox 路径: %w", err)
	}
	executable := absolute
	if info.IsDir() {
		resolved, resolveErr := resolveExecutableInDir(absolute, hostOS)
		if resolveErr != nil {
			return "", BuildInfo{}, resolveErr
		}
		executable = resolved
	}
	// 解析真实路径以解决 symlink 问题
	if realPath, err := filepath.EvalSymlinks(executable); err == nil {
		executable = realPath
	}
	build, err := inspectBuild(executable, hostOS, allowAnyName)
	if err != nil {
		return "", BuildInfo{}, err
	}
	if build.Path != "" {
		return build.Path, build, nil
	}
	return executable, build, nil
}

func resolveExecutableInDir(dir string, hostOS string) (string, error) {
	var candidates []string
	switch hostOS {
	case "windows":
		candidates = []string{
			filepath.Join(dir, "camoufox.exe"),
		}
	case "linux":
		candidates = []string{
			filepath.Join(dir, "camoufox-bin"),
			filepath.Join(dir, "camoufox"),
		}
	case "darwin":
		candidates = []string{
			filepath.Join(dir, "Camoufox.app", "Contents", "MacOS", "camoufox"),
			filepath.Join(dir, "Contents", "MacOS", "camoufox"),
			filepath.Join(dir, "camoufox"),
		}
	default:
		return "", fmt.Errorf("Camoufox 不支持 %s", hostOS)
	}
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("目录 %s 中未找到 Camoufox 可执行文件", dir)
}

// IsCamoufoxExecutableName 判断文件名是否为各平台 Camoufox 可执行文件
func IsCamoufoxExecutableName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "camoufox.exe", "camoufox-bin", "camoufox":
		return true
	default:
		return false
	}
}

// InspectBuild 读取已安装 Camoufox 可执行文件的版本与能力元数据
func InspectBuild(executable string) (BuildInfo, error) {
	return inspectBuild(executable, runtime.GOOS, true)
}

func inspectBuild(executable string, hostOS string, allowAnyName bool) (BuildInfo, error) {
	absolute, err := filepath.Abs(executable)
	if err != nil {
		return BuildInfo{}, fmt.Errorf("解析 Camoufox 路径: %w", err)
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return BuildInfo{}, fmt.Errorf("读取 Camoufox 可执行文件: %w", err)
	}
	if info.IsDir() {
		return BuildInfo{}, errors.New("Camoufox 路径是目录")
	}
	if hostOS != "windows" && info.Mode()&0o111 == 0 {
		return BuildInfo{}, fmt.Errorf("Camoufox 文件缺少可执行权限: %s", absolute)
	}
	// 解析软链目标以读取真实目录中的 application.ini / camoufox.cfg / omni.ja / fonts
	target := absolute
	if resolved, evalErr := filepath.EvalSymlinks(absolute); evalErr == nil && resolved != "" {
		target = resolved
	}
	// 兼容 Linux/macOS 系统包管理器在 /usr/bin/camoufox 安装的非 Python POSIX shell 包装脚本（例如 exec /opt/camoufox/camoufox "$@"）
	if hostOS != "windows" && !hasFirefoxEngineFiles(target) {
		if wrapped := resolvePOSIXWrapperTarget(target); wrapped != "" {
			target = wrapped
		}
	}
	baseLower := strings.ToLower(filepath.Base(target))
	if hostOS == "windows" && !strings.HasSuffix(baseLower, ".exe") {
		return BuildInfo{}, fmt.Errorf("Windows Camoufox 可执行文件须为 .exe: %s", filepath.Base(target))
	}
	switch strings.TrimSuffix(baseLower, ".exe") {
	case "crashreporter", "updater", "pingsender", "minidump-analyzer",
		"default-browser-agent", "plugin-container", "glxtest", "vaapitest",
		"private_browsing", "nmhproxy", "maintenanceservice",
		"maintenanceservice_installer", "notificationserver", "helper", "crashhelper":
		return BuildInfo{}, fmt.Errorf("路径指向附属工具而非 Camoufox 主程序: %s", filepath.Base(target))
	}
	switch filepath.Ext(baseLower) {
	case ".cfg", ".ini", ".json", ".ja", ".dll", ".so", ".dylib", ".txt", ".log", ".md", ".xml", ".js", ".mjs", ".css", ".html", ".png", ".ico", ".svg", ".ttf", ".otf", ".woff", ".woff2":
		return BuildInfo{}, fmt.Errorf("路径不是可执行程序: %s", filepath.Base(target))
	}
	nameOK := IsCamoufoxExecutableName(filepath.Base(absolute)) || IsCamoufoxExecutableName(filepath.Base(target))
	appName, vendor, version, buildID, iniErr := readApplicationINI(target)
	markers := hasCamoufoxMarkers(target)
	metaCamoufox := strings.EqualFold(appName, "camoufox") || strings.EqualFold(vendor, "camoufox") || markers

	if !allowAnyName && !nameOK && !metaCamoufox {
		return BuildInfo{}, fmt.Errorf("不是 Camoufox 可执行文件: %s", filepath.Base(absolute))
	}
	// 即使显式指定 camoufox_path（allowAnyName=true），也不允许放行无 Camoufox 特征的普通 Firefox，
	// 避免在缺失 CAMOU_CONFIG 指纹注入保护的情况下裸奔启动。
	if !metaCamoufox && !nameOK {
		if appName != "" && !strings.EqualFold(appName, "camoufox") {
			return BuildInfo{}, fmt.Errorf("不是有效的 Camoufox（检测到 %s，缺少 Camoufox 特征文件）", appName)
		}
		return BuildInfo{}, fmt.Errorf("不是 Camoufox 可执行文件: %s", filepath.Base(absolute))
	}
	// 若目录中已存在标准 Camoufox 主程序但显式路径指向同目录其他二进制（如未知附属工具），拒绝误选。
	if allowAnyName && !nameOK {
		if siblingMain, siblingErr := resolveExecutableInDir(filepath.Dir(target), hostOS); siblingErr == nil && siblingMain != "" {
			if canonicalPathKey(siblingMain, hostOS) != canonicalPathKey(target, hostOS) {
				return BuildInfo{}, fmt.Errorf("路径指向附属文件而非同目录 Camoufox 主程序（应使用 %s）", siblingMain)
			}
		}
	}
	// 所有有效 Camoufox 浏览器均必须同级（或 macOS Resources）存在 Gecko 引擎文件（omni.ja / xul.dll / libxul.so / XUL / platform.ini），
	// 彻底拒绝 pip/uv/pipx 安装的 Python CLI 入口脚本或残缺目录。
	if !hasFirefoxEngineFiles(target) {
		return BuildInfo{}, fmt.Errorf("缺少 Gecko 引擎文件（omni.ja / libxul），可能为 Python CLI 包装程序或残缺安装: %s", target)
	}
	if !metaCamoufox && iniErr == nil && appName != "" && !strings.EqualFold(appName, "camoufox") {
		return BuildInfo{}, fmt.Errorf("不是有效的 Camoufox（%s）", appName)
	}
	bare := NormalizeReleaseVersion(version)
	major, _ := ParseFirefoxMajor(bare)
	bidiStealth, _ := hasBiDiStealthInOmni(omniJarPath(target, hostOS))
	hasWinFonts := hasWindowsFontsForExecutable(target, hostOS)

	build := BuildInfo{
		Path:            target,
		Version:         bare,
		BuildID:         buildID,
		FirefoxMajor:    major,
		Builtin:         bare == BuiltinRelease,
		SameMajor:       major == camoufoxFirefoxMajor,
		BiDiStealth:     bidiStealth,
		HasWindowsFonts: hasWinFonts,
		Warning:         buildCompatibilityWarning(bare, major, hasWinFonts, hostOS),
	}
	return build, nil
}

func buildCompatibilityWarning(version string, major int, hasWinFonts bool, hostOS string) string {
	var parts []string
	if major > 0 && major != camoufoxFirefoxMajor {
		parts = append(parts, fmt.Sprintf("检测到本机 Camoufox %s（Firefox %d），与内置 SpiderMonkey %d 主版本不同；登录期已自动对齐 UA", version, major, camoufoxFirefoxMajor))
	}
	if hostOS != "windows" && !hasWinFonts {
		parts = append(parts, "未检测到随包 Windows 字体分包，登录窗口将跳过 Windows 字体强制列表以保证页面正常渲染")
	}
	return strings.Join(parts, "；")
}

func camoufoxResourceDirs(executable string) []string {
	dir := filepath.Dir(executable)
	return []string{
		dir,
		filepath.Join(filepath.Dir(dir), "Resources"),
	}
}

func hasCamoufoxMarkers(executable string) bool {
	for _, rdir := range camoufoxResourceDirs(executable) {
		if _, err := os.Stat(filepath.Join(rdir, "camoufox.cfg")); err == nil {
			return true
		}
		if _, err := os.Stat(filepath.Join(rdir, "properties.json")); err == nil {
			return true
		}
	}
	return false
}

// resolvePOSIXWrapperTarget 解析 Linux/macOS 系统包（如 /usr/bin/camoufox）安装的 POSIX shell 包装脚本，
// 提取其中指向真实 Camoufox 二进制的绝对路径；严格忽略 Python 脚本与超长文件。
func resolvePOSIXWrapperTarget(scriptPath string) string {
	info, err := os.Stat(scriptPath)
	if err != nil || info.IsDir() || info.Size() <= 2 || info.Size() > 16*1024 {
		return ""
	}
	raw, err := os.ReadFile(scriptPath)
	if err != nil || len(raw) < 3 || raw[0] != '#' || raw[1] != '!' {
		return ""
	}
	firstLine := string(raw)
	if nl := strings.IndexByte(firstLine, '\n'); nl >= 0 {
		firstLine = firstLine[:nl]
	}
	shebangLower := strings.ToLower(firstLine)
	if strings.Contains(shebangLower, "python") {
		return ""
	}
	if !strings.Contains(shebangLower, "sh") && !strings.Contains(shebangLower, "bash") && !strings.Contains(shebangLower, "zsh") {
		return ""
	}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		for _, field := range strings.Fields(line) {
			token := strings.Trim(field, `"'`)
			if !strings.HasPrefix(token, "/") {
				continue
			}
			base := strings.ToLower(filepath.Base(token))
			if !IsCamoufoxExecutableName(base) {
				continue
			}
			if st, statErr := os.Stat(token); statErr == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
				if resolved, evalErr := filepath.EvalSymlinks(token); evalErr == nil && resolved != "" {
					return resolved
				}
				return token
			}
		}
	}
	return ""
}

// hasFirefoxEngineFiles 检查可执行文件同级或 macOS Resources 目录中是否包含 Gecko/Firefox 引擎文件，
// 用于区分真正的 Camoufox 浏览器与 pip/uv/pipx 安装的 Python CLI 入口（Scripts/camoufox.exe）。
func hasFirefoxEngineFiles(executable string) bool {
	for _, rdir := range camoufoxResourceDirs(executable) {
		for _, marker := range []string{"omni.ja", "xul.dll", "libxul.so", "XUL", "platform.ini"} {
			if info, err := os.Stat(filepath.Join(rdir, marker)); err == nil && !info.IsDir() {
				return true
			}
		}
	}
	return false
}

func readApplicationINI(executable string) (appName string, vendor string, version string, buildID string, err error) {
	for _, rdir := range camoufoxResourceDirs(executable) {
		data, readErr := os.ReadFile(filepath.Join(rdir, "application.ini"))
		if errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr != nil {
			return "", "", "", "", fmt.Errorf("读取 application.ini: %w", readErr)
		}
		var section string
		scanner := bufio.NewScanner(bytes.NewReader(data))
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "#") {
				continue
			}
			if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
				section = line
				continue
			}
			if section != "" && section != "[App]" {
				continue
			}
			if key, val, ok := strings.Cut(line, "="); ok {
				switch strings.TrimSpace(key) {
				case "Name":
					appName = strings.TrimSpace(val)
				case "Vendor":
					vendor = strings.TrimSpace(val)
				case "Version":
					version = strings.TrimSpace(val)
				case "BuildID":
					buildID = strings.TrimSpace(val)
				}
			}
		}
		if version != "" {
			return appName, vendor, version, buildID, nil
		}
	}
	return "", "", "", "", errors.New("缺少 application.ini 版本信息")
}

func omniJarPath(executable string, hostOS string) string {
	dir := filepath.Dir(executable)
	if hostOS == "darwin" {
		return filepath.Join(filepath.Dir(dir), "Resources", "omni.ja")
	}
	return filepath.Join(dir, "omni.ja")
}

var omniStealthCache struct {
	mu    sync.Mutex
	items map[string]cachedOmniResult
}

type cachedOmniResult struct {
	size    int64
	modTime int64
	stealth bool
}

func hasBiDiStealthInOmni(omniPath string) (bool, bool) {
	info, err := os.Stat(omniPath)
	if err != nil || info.IsDir() {
		return false, false
	}
	mod := info.ModTime().UnixNano()
	omniStealthCache.mu.Lock()
	if cached, ok := omniStealthCache.items[omniPath]; ok && cached.size == info.Size() && cached.modTime == mod {
		omniStealthCache.mu.Unlock()
		return cached.stealth, true
	}
	omniStealthCache.mu.Unlock()

	zr, err := zip.OpenReader(omniPath)
	if err != nil {
		return false, false
	}
	defer zr.Close()
	stealth := false
	for _, entry := range zr.File {
		if entry.Name != "chrome/remote/content/shared/Realm.sys.mjs" {
			continue
		}
		rc, openErr := entry.Open()
		if openErr != nil {
			return false, false
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, 2<<20))
		_ = rc.Close()
		if readErr != nil {
			return false, false
		}
		stealth = bytes.Contains(data, []byte("invisibleToContent"))
		break
	}
	omniStealthCache.mu.Lock()
	if omniStealthCache.items == nil {
		omniStealthCache.items = make(map[string]cachedOmniResult)
	}
	omniStealthCache.items[omniPath] = cachedOmniResult{size: info.Size(), modTime: mod, stealth: stealth}
	omniStealthCache.mu.Unlock()
	return stealth, true
}

func hasWindowsFontsForExecutable(executable string, hostOS string) bool {
	switch hostOS {
	case "windows":
		return true
	case "linux":
		dir := filepath.Dir(executable)
		if _, err := os.Stat(filepath.Join(dir, "fontconfig", "windows", "fonts.conf")); err != nil {
			return false
		}
		if _, err := os.Stat(filepath.Join(dir, "fonts", "groups.json")); err == nil {
			return true
		}
		entries, err := os.ReadDir(filepath.Join(dir, "fonts", "windows"))
		return err == nil && len(entries) > 0
	case "darwin":
		fontsDir := filepath.Join(filepath.Dir(filepath.Dir(executable)), "Resources", "fonts")
		if _, err := os.Stat(filepath.Join(fontsDir, "TwemojiMozilla.ttf")); err != nil {
			return false
		}
		entries, err := os.ReadDir(fontsDir)
		return err == nil && len(entries) >= 2
	default:
		return false
	}
}

const detectCacheTTL = 5 * time.Second

var detectCache struct {
	mu      sync.Mutex
	key     string
	expires time.Time
	catalog LocalCatalog
}

// InvalidateDetectionCache 清空本地 Camoufox 探测缓存（配置变更或手动刷新状态时调用）
func InvalidateDetectionCache() {
	detectCache.mu.Lock()
	detectCache.key = ""
	detectCache.expires = time.Time{}
	detectCache.catalog = LocalCatalog{}
	detectCache.mu.Unlock()
}

func detectCacheKey(opts DetectOptions, hostOS string) string {
	var b strings.Builder
	b.WriteString(hostOS)
	b.WriteByte('|')
	b.WriteString(strings.TrimSpace(opts.ExplicitPath))
	b.WriteByte('|')
	b.WriteString(strings.TrimSpace(os.Getenv("CAMOUFOX_PATH")))
	b.WriteByte('|')
	b.WriteString(strings.TrimSpace(os.Getenv("AISTUDIO2API_CAMOUFOX_PATH")))
	b.WriteByte('|')
	b.WriteString(strings.TrimSpace(os.Getenv("CAMOUFOX_INSTALL_DIR")))
	b.WriteByte('|')
	b.WriteString(strings.TrimSpace(os.Getenv("PLAYWRIGHT_BROWSERS_PATH")))
	for _, d := range opts.ExtraDirs {
		b.WriteByte('|')
		b.WriteString(strings.TrimSpace(d))
	}
	return b.String()
}

// DetectLocalInstallations 只读扫描本机已安装的 Camoufox（不走缓存），并按优先级与版本匹配度排序
func DetectLocalInstallations(opts DetectOptions) LocalCatalog {
	return detectLocalInstallationsForOS(opts, runtime.GOOS)
}

// DetectLocalInstallationsCached 带短 TTL 缓存的只读探测，供 /status 轮询避免高频 stat/zip 扫描
func DetectLocalInstallationsCached(opts DetectOptions) LocalCatalog {
	key := detectCacheKey(opts, runtime.GOOS)
	now := time.Now()
	detectCache.mu.Lock()
	if detectCache.key == key && now.Before(detectCache.expires) {
		cached := detectCache.catalog
		cached.Installations = slices.Clone(cached.Installations)
		detectCache.mu.Unlock()
		return cached
	}
	detectCache.mu.Unlock()

	fresh := detectLocalInstallationsForOS(opts, runtime.GOOS)
	detectCache.mu.Lock()
	detectCache.key = key
	detectCache.expires = time.Now().Add(detectCacheTTL)
	detectCache.catalog = fresh
	detectCache.catalog.Installations = slices.Clone(fresh.Installations)
	detectCache.mu.Unlock()
	return fresh
}

// FindBestLocal 返回当前最适合用于隔离登录的本地 Camoufox 安装；显式配置路径无效时同时返回明确错误
func FindBestLocal(opts DetectOptions) (LocalInstallation, bool, error) {
	catalog := DetectLocalInstallations(opts)
	if len(catalog.Installations) > 0 {
		return catalog.Installations[0], true, nil
	}
	if catalog.ExplicitError != "" {
		return LocalInstallation{}, false, errors.New(catalog.ExplicitError)
	}
	return LocalInstallation{}, false, nil
}

func detectLocalInstallationsForOS(opts DetectOptions, hostOS string) LocalCatalog {
	catalog := LocalCatalog{
		BuiltinVersion: BuiltinRelease,
		FirefoxMajor:   camoufoxFirefoxMajor,
		Installations:  make([]LocalInstallation, 0),
	}
	seen := make(map[string]struct{})
	addCandidate := func(path string, source string, allowAnyName bool) error {
		if strings.TrimSpace(path) == "" {
			return nil
		}
		exe, build, err := validateExecutablePathForOS(path, hostOS, allowAnyName)
		if err != nil {
			return err
		}
		key := canonicalPathKey(exe, hostOS)
		if _, dup := seen[key]; dup {
			return nil
		}
		seen[key] = struct{}{}
		catalog.Installations = append(catalog.Installations, LocalInstallation{
			BuildInfo: build,
			Dir:       filepath.Dir(exe),
			Source:    source,
		})
		return nil
	}
	scanSubdirs := func(parent string, source string) {
		parent = strings.TrimSpace(parent)
		if parent == "" {
			return
		}
		_ = addCandidate(parent, source, false)
		entries, err := os.ReadDir(parent)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			_ = addCandidate(filepath.Join(parent, entry.Name()), source, false)
		}
	}

	// 1. 插件显式配置 camoufox_path
	if explicit := strings.TrimSpace(opts.ExplicitPath); explicit != "" {
		if err := addCandidate(explicit, "config", true); err != nil {
			catalog.ExplicitError = fmt.Sprintf("camoufox_path 配置无效: %v", err)
		}
	}

	// 2. 环境变量 CAMOUFOX_PATH / AISTUDIO2API_CAMOUFOX_PATH
	for _, envKey := range []string{"CAMOUFOX_PATH", "AISTUDIO2API_CAMOUFOX_PATH"} {
		if envPath := strings.TrimSpace(os.Getenv(envKey)); envPath != "" {
			if err := addCandidate(envPath, "env", true); err != nil && catalog.ExplicitError == "" {
				catalog.ExplicitError = fmt.Sprintf("%s 无效: %v", envKey, err)
			}
		}
	}

	// 3. 插件数据目录与运行目录下手动放置的 Camoufox（仅只读探测，绝不下载）
	for _, extraDir := range opts.ExtraDirs {
		extraDir = expandHomePath(extraDir)
		if extraDir == "" {
			continue
		}
		_ = addCandidate(extraDir, "plugin_dir", false)
		_ = addCandidate(filepath.Join(extraDir, "camoufox"), "plugin_dir", false)
		_ = addCandidate(filepath.Join(extraDir, "runtime", "camoufox"), "plugin_dir", false)
		scanSubdirs(filepath.Join(extraDir, "camoufox-versions"), "plugin_dir")
		scanSubdirs(filepath.Join(extraDir, "runtime", "camoufox-versions"), "plugin_dir")
	}

	// 4. 独立版 AIStudio2API 桌面端默认数据目录（macOS: ~/Library/Application Support/AIStudio2API/runtime，
	//    Linux: ~/.config/AIStudio2API/runtime & ~/.local/share/AIStudio2API/runtime，
	//    Windows: %APPDATA%\AIStudio2API\runtime & %LOCALAPPDATA%\AIStudio2API\runtime）
	for _, runtimeDir := range standaloneAIStudioRuntimeDirs(hostOS) {
		_ = addCandidate(filepath.Join(runtimeDir, "camoufox"), "aistudio2api_desktop", false)
		scanSubdirs(filepath.Join(runtimeDir, "camoufox-versions"), "aistudio2api_desktop")
	}

	// 5. 当前工作目录、可执行文件旁、及用户常见共享 runtime 目录（~/runtime、~/.aistudio2api/runtime、~/.gemini-web2api/runtime、~/.cli-proxy-api/runtime）
	var runtimeDirs []string
	appendRuntimeDir := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir != "" && !slices.Contains(runtimeDirs, dir) {
			runtimeDirs = append(runtimeDirs, dir)
		}
	}
	if abs, err := filepath.Abs("runtime"); err == nil {
		appendRuntimeDir(abs)
	}
	if self, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(self)
		if abs, absErr := filepath.Abs(filepath.Join(exeDir, "runtime")); absErr == nil {
			appendRuntimeDir(abs)
		}
		_ = addCandidate(filepath.Join(exeDir, "camoufox"), "runtime", false)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		appendRuntimeDir(filepath.Join(home, "runtime"))
		appendRuntimeDir(filepath.Join(home, ".aistudio2api", "runtime"))
		appendRuntimeDir(filepath.Join(home, ".gemini-web2api", "runtime"))
		appendRuntimeDir(filepath.Join(home, ".cli-proxy-api", "runtime"))
	}
	for _, runtimeDir := range runtimeDirs {
		_ = addCandidate(filepath.Join(runtimeDir, "camoufox"), "runtime", false)
		scanSubdirs(filepath.Join(runtimeDir, "camoufox-versions"), "runtime")
	}

	// 5. CAMOUFOX_INSTALL_DIR（camoufox-js 等社区工具常见环境变量）
	if envDir := strings.TrimSpace(os.Getenv("CAMOUFOX_INSTALL_DIR")); envDir != "" {
		scanSubdirs(envDir, "env_dir")
	}

	// 6. 平台常见应用安装目录
	for _, appDir := range platformAppDirs(hostOS) {
		_ = addCandidate(appDir, "app_dir", false)
	}

	// 7. Python camoufox / camoufox-js 默认缓存目录（含 versions/、browsers/、browsers/official/ 等嵌套目录及 Windows Store Python 沙箱缓存）
	for _, dir := range camoufoxDefaultCacheDirs(hostOS) {
		scanSubdirs(dir, "camoufox_cache")
		scanSubdirs(filepath.Join(dir, "versions"), "camoufox_cache")
		browsersDir := filepath.Join(dir, "browsers")
		scanSubdirs(browsersDir, "camoufox_cache")
		if entries, err := os.ReadDir(browsersDir); err == nil {
			for _, entry := range entries {
				if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
					scanSubdirs(filepath.Join(browsersDir, entry.Name()), "camoufox_cache")
				}
			}
		}
	}
	for _, dir := range playwrightDefaultCacheDirs(hostOS) {
		scanSubdirs(dir, "playwright_cache")
	}

	// 8. 系统 PATH（遍历 PATH 全目录，避免 Python Scripts\camoufox.exe 等 CLI 包装程序排在前面时遮蔽后面的真实 Camoufox 浏览器）
	var binNames []string
	switch hostOS {
	case "windows":
		binNames = []string{"camoufox.exe"}
	case "linux":
		binNames = []string{"camoufox-bin", "camoufox"}
	default:
		binNames = []string{"camoufox"}
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		for _, name := range binNames {
			candidate := filepath.Join(dir, name)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				_ = addCandidate(candidate, "path", false)
			}
		}
	}
	for _, name := range binNames {
		if found, err := exec.LookPath(name); err == nil && found != "" {
			_ = addCandidate(found, "path", false)
		}
	}

	sortInstallations(catalog.Installations)
	return catalog
}

func sortInstallations(items []LocalInstallation) {
	slices.SortStableFunc(items, func(a, b LocalInstallation) int {
		sa, sb := installationRank(a), installationRank(b)
		if sa != sb {
			if sa > sb {
				return -1
			}
			return 1
		}
		if a.FirefoxMajor != b.FirefoxMajor {
			if a.FirefoxMajor > b.FirefoxMajor {
				return -1
			}
			return 1
		}
		return compareReleaseVersionsDesc(a.Version, b.Version)
	})
}

// compareReleaseVersionsDesc 按数值分段降序比较版本号（例如 159.0-beta.44 > 159.0-beta.9）
func compareReleaseVersionsDesc(a, b string) int {
	pa := splitVersionTokens(a)
	pb := splitVersionTokens(b)
	n := min(len(pa), len(pb))
	for i := range n {
		if pa[i].isNum && pb[i].isNum {
			if pa[i].num != pb[i].num {
				if pa[i].num > pb[i].num {
					return -1
				}
				return 1
			}
			continue
		}
		if pa[i].raw != pb[i].raw {
			if pa[i].raw > pb[i].raw {
				return -1
			}
			return 1
		}
	}
	if len(pa) != len(pb) {
		if len(pa) > len(pb) {
			return -1
		}
		return 1
	}
	return 0
}

type versionToken struct {
	raw   string
	num   int
	isNum bool
}

func splitVersionTokens(v string) []versionToken {
	var tokens []versionToken
	i := 0
	for i < len(v) {
		c := v[i]
		if c == '.' || c == '-' || c == '_' || c == '+' {
			i++
			continue
		}
		start := i
		if c >= '0' && c <= '9' {
			for i < len(v) && v[i] >= '0' && v[i] <= '9' {
				i++
			}
			val, err := strconv.Atoi(v[start:i])
			tokens = append(tokens, versionToken{raw: v[start:i], num: val, isNum: err == nil})
			continue
		}
		for i < len(v) && !(v[i] == '.' || v[i] == '-' || v[i] == '_' || v[i] == '+' || (v[i] >= '0' && v[i] <= '9')) {
			i++
		}
		tokens = append(tokens, versionToken{raw: strings.ToLower(v[start:i])})
	}
	return tokens
}

func installationRank(item LocalInstallation) int {
	score := 0
	switch item.Source {
	case "config":
		score += 10000
	case "env":
		score += 9000
	case "plugin_dir":
		score += 500
	case "aistudio2api_desktop":
		score += 475
	case "runtime":
		score += 450
	case "app_dir":
		score += 400
	case "env_dir":
		score += 350
	case "camoufox_cache":
		score += 300
	case "playwright_cache":
		score += 200
	case "path":
		score += 100
	}
	if item.Builtin {
		score += 4000
	}
	if item.SameMajor {
		score += 2000
	}
	if item.BiDiStealth {
		score += 800
	}
	if item.HasWindowsFonts {
		score += 400
	}
	return score
}

func canonicalPathKey(path string, hostOS string) string {
	cleaned := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		cleaned = resolved
	}
	if hostOS == "windows" {
		return strings.ToLower(cleaned)
	}
	return cleaned
}

// standaloneAIStudioRuntimeDirs 返回独立版 AIStudio2API 在各平台默认存放 runtime/camoufox 的目录
func standaloneAIStudioRuntimeDirs(hostOS string) []string {
	var dirs []string
	appendUnique := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir != "" && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	home, _ := os.UserHomeDir()
	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		appendUnique(filepath.Join(cfgDir, "AIStudio2API", "runtime"))
	}
	switch hostOS {
	case "darwin":
		if home != "" {
			appendUnique(filepath.Join(home, "Library", "Application Support", "AIStudio2API", "runtime"))
		}
	case "windows":
		for _, envKey := range []string{"APPDATA", "LOCALAPPDATA", "ProgramFiles"} {
			if root := strings.TrimSpace(os.Getenv(envKey)); root != "" {
				appendUnique(filepath.Join(root, "AIStudio2API", "runtime"))
			}
		}
		if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
			appendUnique(filepath.Join(local, "Programs", "AIStudio2API", "runtime"))
		}
	default:
		if xdgCfg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdgCfg != "" {
			appendUnique(filepath.Join(xdgCfg, "AIStudio2API", "runtime"))
		}
		if xdgData := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdgData != "" {
			appendUnique(filepath.Join(xdgData, "AIStudio2API", "runtime"))
		}
		if home != "" {
			appendUnique(filepath.Join(home, ".config", "AIStudio2API", "runtime"))
			appendUnique(filepath.Join(home, ".local", "share", "AIStudio2API", "runtime"))
		}
	}
	return dirs
}

func platformAppDirs(hostOS string) []string {
	var dirs []string
	home, _ := os.UserHomeDir()
	switch hostOS {
	case "darwin":
		dirs = append(dirs, "/Applications/Camoufox.app")
		if home != "" {
			dirs = append(dirs,
				filepath.Join(home, "Applications", "Camoufox.app"),
				filepath.Join(home, "Library", "Application Support", "camoufox"),
			)
		}
	case "windows":
		for _, root := range []string{
			strings.TrimSpace(os.Getenv("ProgramFiles")),
			strings.TrimSpace(os.Getenv("ProgramFiles(x86)")),
			strings.TrimSpace(os.Getenv("LOCALAPPDATA")),
			strings.TrimSpace(os.Getenv("APPDATA")),
		} {
			if root != "" {
				dirs = append(dirs,
					filepath.Join(root, "Camoufox"),
					filepath.Join(root, "Programs", "Camoufox"),
				)
			}
		}
	case "linux":
		dirs = append(dirs,
			"/opt/camoufox",
			"/usr/local/lib/camoufox",
			"/usr/lib/camoufox",
			"/usr/share/camoufox",
			"/usr/local/bin/camoufox",
			"/usr/bin/camoufox",
		)
		if home != "" {
			dirs = append(dirs, filepath.Join(home, ".local", "share", "camoufox"))
		}
	}
	return dirs
}

func camoufoxDefaultCacheDirs(hostOS string) []string {
	var dirs []string
	switch hostOS {
	case "windows":
		for _, root := range []string{
			strings.TrimSpace(os.Getenv("LOCALAPPDATA")),
			strings.TrimSpace(os.Getenv("APPDATA")),
		} {
			if root != "" {
				dirs = append(dirs,
					filepath.Join(root, "camoufox", "camoufox", "Cache"),
					filepath.Join(root, "camoufox", "Cache"),
					filepath.Join(root, "camoufox"),
				)
			}
		}
		// 兼容 Microsoft Store 版 Python 沙箱重定向写入的 LocalCache\Local\camoufox 路径
		if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
			if pkgEntries, err := os.ReadDir(filepath.Join(local, "Packages")); err == nil {
				for _, entry := range pkgEntries {
					if !entry.IsDir() {
						continue
					}
					if strings.HasPrefix(strings.ToLower(entry.Name()), "pythonsoftwarefoundation.python.") {
						sandboxBase := filepath.Join(local, "Packages", entry.Name(), "LocalCache", "Local", "camoufox")
						dirs = append(dirs,
							filepath.Join(sandboxBase, "camoufox", "Cache"),
							filepath.Join(sandboxBase, "Cache"),
							sandboxBase,
						)
					}
				}
			}
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			dirs = append(dirs, filepath.Join(home, ".cache", "camoufox"))
		}
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			dirs = append(dirs, filepath.Join(home, "Library", "Caches", "camoufox"))
		}
	default:
		if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
			dirs = append(dirs, filepath.Join(xdg, "camoufox"))
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			dirs = append(dirs, filepath.Join(home, ".cache", "camoufox"))
		}
	}
	return dirs
}

func playwrightDefaultCacheDirs(hostOS string) []string {
	var dirs []string
	if env := strings.TrimSpace(os.Getenv("PLAYWRIGHT_BROWSERS_PATH")); env != "" && env != "0" {
		dirs = append(dirs, env)
	}
	switch hostOS {
	case "windows":
		if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
			dirs = append(dirs, filepath.Join(local, "ms-playwright"))
		}
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			dirs = append(dirs, filepath.Join(home, "Library", "Caches", "ms-playwright"))
		}
	default:
		if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
			dirs = append(dirs, filepath.Join(xdg, "ms-playwright"))
		} else if home, err := os.UserHomeDir(); err == nil && home != "" {
			dirs = append(dirs, filepath.Join(home, ".cache", "ms-playwright"))
		}
	}
	return dirs
}
