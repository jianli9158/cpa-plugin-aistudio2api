package camoufoxnative

import (
	"archive/zip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func createFakeCamoufoxInstall(t *testing.T, root string, hostOS string, version string, opts struct {
	name            string
	bidiStealth     bool
	withWinFonts    bool
	nonExecutable   bool
	customExeName   string
}) string {
	t.Helper()
	var exePath, resourcesDir string
	switch hostOS {
	case "darwin":
		macosDir := filepath.Join(root, "Camoufox.app", "Contents", "MacOS")
		resourcesDir = filepath.Join(root, "Camoufox.app", "Contents", "Resources")
		if err := os.MkdirAll(macosDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(resourcesDir, 0o755); err != nil {
			t.Fatal(err)
		}
		exeName := opts.customExeName
		if exeName == "" {
			exeName = "camoufox"
		}
		exePath = filepath.Join(macosDir, exeName)
	case "windows":
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		resourcesDir = root
		exeName := opts.customExeName
		if exeName == "" {
			exeName = "camoufox.exe"
		}
		exePath = filepath.Join(root, exeName)
	default:
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		resourcesDir = root
		exeName := opts.customExeName
		if exeName == "" {
			exeName = "camoufox-bin"
		}
		exePath = filepath.Join(root, exeName)
	}

	mode := os.FileMode(0o755)
	if opts.nonExecutable {
		mode = 0o644
	}
	if err := os.WriteFile(exePath, []byte("#!/bin/sh\nexit 0\n"), mode); err != nil {
		t.Fatal(err)
	}

	appName := opts.name
	if appName == "" {
		appName = "Camoufox"
	}
	ini := "[App]\nVendor=Mozilla\nName=" + appName + "\nVersion=" + version + "\nBuildID=20261201000000\n"
	if err := os.WriteFile(filepath.Join(resourcesDir, "application.ini"), []byte(ini), 0o644); err != nil {
		t.Fatal(err)
	}

	// Write omni.ja
	omniPath := filepath.Join(resourcesDir, "omni.ja")
	f, err := os.Create(omniPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("chrome/remote/content/shared/Realm.sys.mjs")
	if err != nil {
		t.Fatal(err)
	}
	body := "export class Realm {}"
	if opts.bidiStealth {
		body = "export class Realm { invisibleToContent = true; }"
	}
	if _, err := w.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if opts.withWinFonts {
		switch hostOS {
		case "darwin":
			fontsDir := filepath.Join(resourcesDir, "fonts")
			if err := os.MkdirAll(fontsDir, 0o755); err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(filepath.Join(fontsDir, "TwemojiMozilla.ttf"), []byte("ttf"), 0o644)
			_ = os.WriteFile(filepath.Join(fontsDir, "arial.ttf"), []byte("ttf"), 0o644)
		case "linux":
			fcDir := filepath.Join(resourcesDir, "fontconfig", "windows")
			winFonts := filepath.Join(resourcesDir, "fonts", "win")
			_ = os.MkdirAll(fcDir, 0o755)
			_ = os.MkdirAll(winFonts, 0o755)
			_ = os.WriteFile(filepath.Join(fcDir, "fonts.conf"), []byte(`<fontconfig><dir prefix="cwd">fonts</dir><const>hintfull</const></fontconfig>`), 0o644)
			_ = os.WriteFile(filepath.Join(resourcesDir, "fonts", "groups.json"), []byte(`{"readBy":{"win":["win"]}}`), 0o644)
			_ = os.WriteFile(filepath.Join(winFonts, "arial.ttf"), []byte("ttf"), 0o644)
		}
	}

	return exePath
}

func TestDetectAndRankLocalCamoufox(t *testing.T) {
	InvalidateDetectionCache()
	t.Cleanup(InvalidateDetectionCache)

	// Isolate env vars so host environment doesn't interfere
	t.Setenv("CAMOUFOX_PATH", "")
	t.Setenv("AISTUDIO2API_CAMOUFOX_PATH", "")
	t.Setenv("CAMOUFOX_INSTALL_DIR", "")
	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", "")

	tmp := t.TempDir()
	hostOS := runtime.GOOS

	// 1. Generic daijro/camoufox 135.0 in playwright cache (no BiDiStealth, no Windows fonts)
	pwCache := filepath.Join(tmp, "ms-playwright")
	daijroDir := filepath.Join(pwCache, "camoufox-135")
	daijroExe := createFakeCamoufoxInstall(t, daijroDir, hostOS, "135.0.1-beta.24", struct {
		name          string
		bidiStealth   bool
		withWinFonts  bool
		nonExecutable bool
		customExeName string
	}{})
	// Stock firefox in playwright cache MUST NOT be matched
	stockFFDir := filepath.Join(pwCache, "firefox-1400")
	createFakeCamoufoxInstall(t, stockFFDir, hostOS, "135.0", struct {
		name          string
		bidiStealth   bool
		withWinFonts  bool
		nonExecutable bool
		customExeName string
	}{name: "Firefox", customExeName: "firefox"})

	// 2. Mag1cFall stealth build 159.0-beta.44-stealth.2 in plugin data dir
	dataDir := filepath.Join(tmp, "data")
	stealthDir := filepath.Join(dataDir, "camoufox-versions", "159.0-beta.44-stealth.2")
	stealthExe := createFakeCamoufoxInstall(t, stealthDir, hostOS, BuiltinRelease, struct {
		name          string
		bidiStealth   bool
		withWinFonts  bool
		nonExecutable bool
		customExeName string
	}{bidiStealth: true, withWinFonts: true})

	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", pwCache)

	catalog := DetectLocalInstallations(DetectOptions{ExtraDirs: []string{dataDir}})
	if len(catalog.Installations) < 2 {
		t.Fatalf("expected at least 2 Camoufox installs, got %+v", catalog.Installations)
	}
	// Stock Firefox must never appear
	for _, inst := range catalog.Installations {
		if strings.Contains(inst.Path, "firefox-1400") {
			t.Fatalf("stock Firefox should never be matched as Camoufox: %+v", inst)
		}
	}
	// Best install must be builtin 159 stealth build ahead of 135 daijro build
	best := catalog.Installations[0]
	if canonicalPathKey(best.Path, hostOS) != canonicalPathKey(stealthExe, hostOS) {
		t.Fatalf("expected builtin stealth build first (%s), got %+v", stealthExe, best)
	}
	if !best.Builtin || !best.SameMajor || !best.BiDiStealth {
		t.Fatalf("unexpected best build capabilities: %+v", best)
	}

	// Explicit config path overrides builtin ranking
	explicitBest, ok, err := FindBestLocal(DetectOptions{
		ExplicitPath: daijroDir,
		ExtraDirs:    []string{dataDir},
	})
	if err != nil || !ok {
		t.Fatalf("FindBestLocal explicit failed: ok=%v err=%v", ok, err)
	}
	if canonicalPathKey(explicitBest.Path, hostOS) != canonicalPathKey(daijroExe, hostOS) {
		t.Fatalf("expected explicit path %s first, got %s", daijroExe, explicitBest.Path)
	}
	if explicitBest.Source != "config" || explicitBest.FirefoxMajor != 135 || explicitBest.SameMajor {
		t.Fatalf("unexpected explicit build metadata: %+v", explicitBest)
	}
	if explicitBest.Warning == "" {
		t.Fatalf("expected compatibility warning for Firefox 135 build")
	}

	// Invalid explicit path populates ExplicitError without crashing
	badCatalog := DetectLocalInstallations(DetectOptions{ExplicitPath: filepath.Join(tmp, "does-not-exist")})
	if badCatalog.ExplicitError == "" {
		t.Fatalf("expected ExplicitError for nonexistent camoufox_path")
	}
}

func TestStandaloneAIStudioDesktopRuntimeDetection(t *testing.T) {
	InvalidateDetectionCache()
	t.Cleanup(InvalidateDetectionCache)

	t.Setenv("CAMOUFOX_PATH", "")
	t.Setenv("AISTUDIO2API_CAMOUFOX_PATH", "")
	t.Setenv("CAMOUFOX_INSTALL_DIR", "")
	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", "")

	tmp := t.TempDir()
	hostOS := runtime.GOOS
	var desktopCamoufoxDir string
	switch hostOS {
	case "darwin":
		t.Setenv("HOME", tmp)
		desktopCamoufoxDir = filepath.Join(tmp, "Library", "Application Support", "AIStudio2API", "runtime", "camoufox")
	case "windows":
		t.Setenv("APPDATA", tmp)
		desktopCamoufoxDir = filepath.Join(tmp, "AIStudio2API", "runtime", "camoufox")
	default:
		t.Setenv("XDG_CONFIG_HOME", tmp)
		desktopCamoufoxDir = filepath.Join(tmp, "AIStudio2API", "runtime", "camoufox")
	}

	exe := createFakeCamoufoxInstall(t, desktopCamoufoxDir, hostOS, BuiltinRelease, struct {
		name          string
		bidiStealth   bool
		withWinFonts  bool
		nonExecutable bool
		customExeName string
	}{bidiStealth: true, withWinFonts: true})

	best, found, err := FindBestLocal(DetectOptions{})
	if err != nil || !found {
		t.Fatalf("expected standalone AIStudio2API desktop Camoufox to be auto-detected, found=%v err=%v", found, err)
	}
	if canonicalPathKey(best.Path, hostOS) != canonicalPathKey(exe, hostOS) {
		t.Fatalf("expected %s, got %s (source=%s)", exe, best.Path, best.Source)
	}
	if best.Source != "aistudio2api_desktop" || !best.Builtin || !best.BiDiStealth {
		t.Fatalf("unexpected desktop Camoufox metadata: %+v", best)
	}
}

func TestValidateExecutableRejectsNonExecutableOnUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permission test")
	}
	tmp := t.TempDir()
	exe := createFakeCamoufoxInstall(t, tmp, runtime.GOOS, "159.0-beta.44-stealth.2", struct {
		name          string
		bidiStealth   bool
		withWinFonts  bool
		nonExecutable bool
		customExeName string
	}{nonExecutable: true})

	if _, _, err := ValidateExecutablePath(exe); err == nil {
		t.Fatalf("expected error for non-executable binary %s", exe)
	}
}

func TestHomeRuntimeAndSymlinkDetection(t *testing.T) {
	InvalidateDetectionCache()
	t.Cleanup(InvalidateDetectionCache)

	t.Setenv("CAMOUFOX_PATH", "")
	t.Setenv("AISTUDIO2API_CAMOUFOX_PATH", "")
	t.Setenv("CAMOUFOX_INSTALL_DIR", "")
	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", "")

	tmp := t.TempDir()
	hostOS := runtime.GOOS
	if hostOS == "windows" {
		t.Setenv("USERPROFILE", tmp)
	} else {
		t.Setenv("HOME", tmp)
	}

	// Simulate ~/runtime/camoufox (like standalone camoufox 152) and ~/.cli-proxy-api/runtime/camoufox
	homeRuntimeDir := filepath.Join(tmp, "runtime", "camoufox")
	exe152 := createFakeCamoufoxInstall(t, homeRuntimeDir, hostOS, "152.0.4-beta.29", struct {
		name          string
		bidiStealth   bool
		withWinFonts  bool
		nonExecutable bool
		customExeName string
	}{})

	catalog := DetectLocalInstallations(DetectOptions{})
	found152 := false
	for _, item := range catalog.Installations {
		if canonicalPathKey(item.Path, hostOS) == canonicalPathKey(exe152, hostOS) {
			found152 = true
			if item.FirefoxMajor != 152 || item.Source != "runtime" {
				t.Fatalf("unexpected ~/runtime/camoufox item: %+v", item)
			}
		}
	}
	if !found152 {
		t.Fatalf("expected ~/runtime/camoufox to be detected, got %+v", catalog.Installations)
	}

	// Symlink in PATH/bin pointing to real Camoufox executable resolves application.ini cleanly
	if hostOS != "windows" {
		binDir := filepath.Join(tmp, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(binDir, "camoufox")
		if err := os.Symlink(exe152, linkPath); err != nil {
			t.Fatal(err)
		}
		resolvedExe, build, err := ValidateExecutablePath(linkPath)
		if err != nil {
			t.Fatalf("ValidateExecutablePath symlink failed: %v", err)
		}
		if canonicalPathKey(resolvedExe, hostOS) != canonicalPathKey(exe152, hostOS) || build.FirefoxMajor != 152 {
			t.Fatalf("unexpected symlink validation result: exe=%s build=%+v", resolvedExe, build)
		}
	}

	// Explicit camoufox_path pointing to stock Firefox must be rejected
	stockFF := createFakeCamoufoxInstall(t, filepath.Join(tmp, "stock-firefox"), hostOS, "135.0", struct {
		name          string
		bidiStealth   bool
		withWinFonts  bool
		nonExecutable bool
		customExeName string
	}{name: "Firefox", customExeName: "firefox"})
	if _, _, err := ValidateExecutablePath(stockFF); err == nil {
		t.Fatalf("expected stock Firefox at explicit camoufox_path to be rejected")
	}

	// Numeric version comparison: 159.0-beta.44 must sort ahead of 159.0-beta.9
	if compareReleaseVersionsDesc("159.0-beta.44", "159.0-beta.9") >= 0 {
		t.Fatalf("expected 159.0-beta.44 to sort ahead of 159.0-beta.9")
	}
}

func TestRejectsPythonCLIWrapperAndAcceptsGeckoEngineAndNestedCache(t *testing.T) {
	InvalidateDetectionCache()
	t.Cleanup(InvalidateDetectionCache)

	t.Setenv("CAMOUFOX_PATH", "")
	t.Setenv("AISTUDIO2API_CAMOUFOX_PATH", "")
	t.Setenv("CAMOUFOX_INSTALL_DIR", "")
	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", "")

	tmp := t.TempDir()
	hostOS := runtime.GOOS
	exeName := "camoufox"
	switch hostOS {
	case "windows":
		exeName = "camoufox.exe"
	case "linux":
		exeName = "camoufox-bin"
	}

	// 1. Python pip/uv CLI wrapper (e.g. Python\...\Scripts\camoufox.exe) has no application.ini or Gecko engine files -> MUST be rejected.
	scriptsDir := filepath.Join(tmp, "Python", "pythoncore-3.14-64", "Scripts")
	if err := os.MkdirAll(scriptsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wrapperPath := filepath.Join(scriptsDir, exeName)
	if err := os.WriteFile(wrapperPath, []byte("#!/usr/bin/env python3\nimport click\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := validateExecutablePathForOS(wrapperPath, hostOS, false); err == nil {
		t.Fatalf("expected Python CLI wrapper %s to be rejected (auto)", wrapperPath)
	}
	if _, _, err := ValidateExecutablePath(wrapperPath); err == nil {
		t.Fatalf("expected Python CLI wrapper %s to be rejected (explicit)", wrapperPath)
	}

	// 1b. Non-browser config/helper files inside a real Camoufox install dir MUST be rejected even when application.ini/camoufox.cfg exist next to them.
	realDir := filepath.Join(tmp, "real-camoufox-for-helper-check")
	_ = createFakeCamoufoxInstall(t, realDir, hostOS, BuiltinRelease, struct {
		name          string
		bidiStealth   bool
		withWinFonts  bool
		nonExecutable bool
		customExeName string
	}{bidiStealth: true})
	var resDir string
	if hostOS == "darwin" {
		resDir = filepath.Join(realDir, "Camoufox.app", "Contents", "Resources")
	} else {
		resDir = realDir
	}
	cfgFile := filepath.Join(resDir, "camoufox.cfg")
	if err := os.WriteFile(cfgFile, []byte("// cfg\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ValidateExecutablePath(cfgFile); err == nil {
		t.Fatalf("expected camoufox.cfg inside valid Camoufox dir to be rejected")
	}
	iniFile := filepath.Join(resDir, "application.ini")
	_ = os.Chmod(iniFile, 0o755)
	if _, _, err := ValidateExecutablePath(iniFile); err == nil {
		t.Fatalf("expected application.ini inside valid Camoufox dir to be rejected")
	}
	helperName := "crashreporter"
	if hostOS == "windows" {
		helperName = "crashreporter.exe"
	}
	helperFile := filepath.Join(filepath.Dir(cfgFile), helperName)
	if err := os.WriteFile(helperFile, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ValidateExecutablePath(helperFile); err == nil {
		t.Fatalf("expected crashreporter helper binary inside Camoufox dir to be rejected")
	}
	// Windows non-.exe file check via cross-OS validator
	winOnlyDir := filepath.Join(tmp, "win-check")
	_ = createFakeCamoufoxInstall(t, winOnlyDir, "windows", BuiltinRelease, struct {
		name          string
		bidiStealth   bool
		withWinFonts  bool
		nonExecutable bool
		customExeName string
	}{})
	winCfg := filepath.Join(winOnlyDir, "camoufox.cfg")
	_ = os.WriteFile(winCfg, []byte("// cfg"), 0o644)
	if _, _, err := validateExecutablePathForOS(winCfg, "windows", true); err == nil {
		t.Fatalf("expected Windows non-.exe camoufox.cfg to be rejected")
	}
	for _, aux := range []string{
		"updater.exe",
		"private_browsing.exe",
		"nmhproxy.exe",
		"maintenanceservice.exe",
		"maintenanceservice_installer.exe",
		"notificationserver.exe",
		"helper.exe",
		"unknown_tool.exe",
	} {
		winHelper := filepath.Join(winOnlyDir, aux)
		_ = os.WriteFile(winHelper, []byte("MZ"), 0o644)
		if _, _, err := validateExecutablePathForOS(winHelper, "windows", true); err == nil {
			t.Fatalf("expected Windows auxiliary executable %s inside Camoufox dir to be rejected", aux)
		}
	}

	// Linux POSIX shell wrapper (e.g. /usr/bin/camoufox -> exec /opt/camoufox/camoufox "$@") resolves to real binary
	if runtime.GOOS != "windows" {
		linuxInstallDir := filepath.Join(tmp, "opt-camoufox")
		linuxRealExe := createFakeCamoufoxInstall(t, linuxInstallDir, "linux", BuiltinRelease, struct {
			name          string
			bidiStealth   bool
			withWinFonts  bool
			nonExecutable bool
			customExeName string
		}{bidiStealth: true})
		usrBinDir := filepath.Join(tmp, "usr-bin")
		if err := os.MkdirAll(usrBinDir, 0o755); err != nil {
			t.Fatal(err)
		}
		shWrapper := filepath.Join(usrBinDir, "camoufox")
		shContent := "#!/bin/sh\nexec \"" + linuxRealExe + "\" \"$@\"\n"
		if err := os.WriteFile(shWrapper, []byte(shContent), 0o755); err != nil {
			t.Fatal(err)
		}
		resolvedExe, build, err := validateExecutablePathForOS(shWrapper, "linux", false)
		if err != nil {
			t.Fatalf("expected POSIX shell wrapper %s to resolve to real Camoufox %s, got err: %v", shWrapper, linuxRealExe, err)
		}
		if canonicalPathKey(resolvedExe, "linux") != canonicalPathKey(linuxRealExe, "linux") || !build.Builtin {
			t.Fatalf("unexpected wrapper resolution: resolved=%s want=%s build=%+v", resolvedExe, linuxRealExe, build)
		}
		// Python wrapper referencing the same path must still be rejected
		pyWrapper := filepath.Join(usrBinDir, "camoufox-py")
		pyContent := "#!/usr/bin/env python3\n# " + linuxRealExe + "\nimport click\n"
		if err := os.WriteFile(pyWrapper, []byte(pyContent), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, _, err := validateExecutablePathForOS(pyWrapper, "linux", true); err == nil {
			t.Fatalf("expected Python wrapper script to stay rejected even if text mentions a camoufox path")
		}
	}

	// 2. Real Camoufox binary packaged with Gecko engine file (omni.ja) even without application.ini -> accepted,
	//    AND not shadowed when Scripts\camoufox comes earlier in PATH.
	engineDir := filepath.Join(tmp, "camoufox-engine")
	if err := os.MkdirAll(engineDir, 0o755); err != nil {
		t.Fatal(err)
	}
	engineBin := filepath.Join(engineDir, exeName)
	if err := os.WriteFile(engineBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(engineDir, "omni.ja"), []byte("PK"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := validateExecutablePathForOS(engineBin, hostOS, false); err != nil {
		t.Fatalf("expected Camoufox binary with omni.ja engine file to be accepted, got err: %v", err)
	}
	t.Setenv("PATH", scriptsDir+string(os.PathListSeparator)+engineDir)
	pathCatalog := DetectLocalInstallations(DetectOptions{})
	foundAfterWrapper := false
	for _, item := range pathCatalog.Installations {
		if canonicalPathKey(item.Path, hostOS) == canonicalPathKey(wrapperPath, hostOS) {
			t.Fatalf("Python CLI wrapper must never appear in detected installations: %+v", item)
		}
		if canonicalPathKey(item.Path, hostOS) == canonicalPathKey(engineBin, hostOS) {
			foundAfterWrapper = true
		}
	}
	if !foundAfterWrapper {
		t.Fatalf("expected real Camoufox binary later in PATH not to be shadowed by Python CLI wrapper, got %+v", pathCatalog.Installations)
	}

	// 3. Nested Windows cache layout: %LOCALAPPDATA%\camoufox\camoufox\Cache\browsers\official\159.0\camoufox.exe
	winLocal := filepath.Join(tmp, "win-local")
	t.Setenv("LOCALAPPDATA", winLocal)
	t.Setenv("APPDATA", filepath.Join(tmp, "win-roaming"))
	t.Setenv("ProgramFiles", filepath.Join(tmp, "win-pf"))
	t.Setenv("ProgramFiles(x86)", filepath.Join(tmp, "win-pf86"))
	nestedWinDir := filepath.Join(winLocal, "camoufox", "camoufox", "Cache", "browsers", "official", "159.0")
	nestedWinExe := createFakeCamoufoxInstall(t, nestedWinDir, "windows", BuiltinRelease, struct {
		name          string
		bidiStealth   bool
		withWinFonts  bool
		nonExecutable bool
		customExeName string
	}{bidiStealth: true, withWinFonts: true})

	winCatalog := detectLocalInstallationsForOS(DetectOptions{}, "windows")
	foundNested := false
	for _, item := range winCatalog.Installations {
		if canonicalPathKey(item.Path, "windows") == canonicalPathKey(nestedWinExe, "windows") {
			foundNested = true
		}
	}
	if !foundNested {
		t.Fatalf("expected nested Windows cache Camoufox %s to be detected, got %+v", nestedWinExe, winCatalog.Installations)
	}

	// 4. Windows Store Python sandboxed cache path: %LOCALAPPDATA%\Packages\PythonSoftwareFoundation.Python.3.14_qbz5n2kfra8p0\LocalCache\Local\camoufox\camoufox\Cache\camoufox.exe
	sandboxDir := filepath.Join(winLocal, "Packages", "PythonSoftwareFoundation.Python.3.14_qbz5n2kfra8p0", "LocalCache", "Local", "camoufox", "camoufox", "Cache")
	sandboxExe := createFakeCamoufoxInstall(t, sandboxDir, "windows", "152.0.4-beta.29", struct {
		name          string
		bidiStealth   bool
		withWinFonts  bool
		nonExecutable bool
		customExeName string
	}{})
	winCatalog2 := detectLocalInstallationsForOS(DetectOptions{}, "windows")
	foundSandbox := false
	for _, item := range winCatalog2.Installations {
		if canonicalPathKey(item.Path, "windows") == canonicalPathKey(sandboxExe, "windows") {
			foundSandbox = true
		}
	}
	if !foundSandbox {
		t.Fatalf("expected Windows Store sandboxed Camoufox %s to be detected, got %+v", sandboxExe, winCatalog2.Installations)
	}
}
