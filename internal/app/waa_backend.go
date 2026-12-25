package app

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

func camoufoxSearchDirsForConfig(cfg config.Config) []string {
	var dirs []string
	for _, raw := range strings.Split(cfg.AuthStates, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		parent := filepath.Dir(raw)
		if parent != "" && parent != "." && parent != raw {
			dirs = append(dirs, parent)
		}
	}
	return dirs
}

// prepareWAABackend 初始化进程内 SpiderMonkey WAA 后端与自适应隔离登录驱动（优先识别本机 Camoufox，缺失时自动回退 Chrome）
func prepareWAABackend(_ context.Context, cfg config.Config, requests *requestRegistry, accounts int, _ string) (string, aistudio.IsolatedLoginDriver, error) {
	driver, err := aistudio.NewAdaptiveLoginDriver(aistudio.AdaptiveLoginOptions{
		Mode:         cfg.LoginBrowser,
		CamoufoxPath: cfg.CamoufoxPath,
		ExtraDirs:    camoufoxSearchDirsForConfig(cfg),
		Timeout:      5 * time.Minute,
		Log: func(level string, message string, attrs ...any) {
			if requests != nil {
				requests.log("auth", level, message, attrs...)
			}
		},
	})
	if err != nil {
		return "", nil, err
	}
	loginStatus := driver.Status(true)
	attrs := []any{
		"accounts", accounts,
		"login_browser_mode", loginStatus.Mode,
		"active_login_browser", loginStatus.ActiveBrowser,
	}
	if loginStatus.CamoufoxAvailable {
		attrs = append(attrs, "camoufox_version", loginStatus.CamoufoxVersion, "camoufox_source", loginStatus.CamoufoxSource)
	}
	requests.logStage("service", "INFO", api.LogStage{Name: "运行时装配", Step: 2, Steps: 3}, "使用 SpiderMonkey WAA 后端", attrs...)
	return "", driver, nil
}

// newWAAWorker 启动账户的进程内 SpiderMonkey Worker
func newWAAWorker(ctx context.Context, accountID string, options camoufoxnative.Options) (*aistudio.NativeWorker, error) {
	return aistudio.NewSpiderMonkeyWorker(ctx, accountID, options)
}
