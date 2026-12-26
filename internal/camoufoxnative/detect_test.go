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
