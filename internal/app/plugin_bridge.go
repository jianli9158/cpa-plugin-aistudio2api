package app

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

const defaultPluginMediaLimit int64 = 256 << 20

type pinnedAccountContextKey struct{}

// WithPinnedAccountID attaches a specific AI Studio account ID (email) to the request context.
func WithPinnedAccountID(ctx context.Context, accountID string) context.Context {
	accountID = strings.ToLower(strings.TrimSpace(accountID))
	if accountID == "" {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = aistudio.ContextWithAccount(ctx, accountID)
	return context.WithValue(ctx, pinnedAccountContextKey{}, accountID)
}

// ContextWithPinnedAccountID is an alias for WithPinnedAccountID.
func ContextWithPinnedAccountID(ctx context.Context, accountID string) context.Context {
	return WithPinnedAccountID(ctx, accountID)
}

// PinnedAccountIDFromContext returns the pinned account ID from context when set.
func PinnedAccountIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(pinnedAccountContextKey{}).(string)
	return strings.ToLower(strings.TrimSpace(v))
}

// PluginRuntime wraps runtimeManager and api.NewHandler for CLIProxyAPI plugin execution.
type PluginRuntime struct {
	Manager *runtimeManager
	Admin   api.AdminService
	Handler http.Handler
	Config  config.Config
}

// NewPluginRuntime creates and initializes a PluginRuntime from config.Config.
func NewPluginRuntime(ctx context.Context, cfg config.Config) (*PluginRuntime, error) {
	authStates := cfg.AuthStates
	proxy := cfg.Proxy
	overrides := dataConfigOverrides{
		authStates: &authStates,
		proxy:      &proxy,
	}
	mgr, err := newRuntimeManager(ctx, "", cfg, overrides)
	if err != nil {
		return nil, err
	}
	mediaDir := ""
	voicesDir := ""
	if cfg.AuthStates != "" {
		firstDir := strings.TrimSpace(strings.Split(cfg.AuthStates, ",")[0])
		if firstDir != "" {
			mediaDir = filepath.Join(firstDir, ".media")
			voicesDir = filepath.Join(firstDir, ".voices")
		}
	}
	handler := api.NewHandler(mgr, api.Config{
		APIKeys:             mgr.currentAPIKey,
		APIKeyState:         mgr.currentAPIKeyState,
		Admin:               mgr,
		MediaDir:            mediaDir,
		MediaLimit:          defaultPluginMediaLimit,
		VoicesDir:           voicesDir,
		MediaLinks:          mgr.mediaLinks,
		ResponseModes:       mgr.responseModes,
		SearchSettings:      mgr.searchSettings,
		FileSharing:         mgr.fileSharing,
		WaitLaunch:          mgr.WaitLaunch,
		EgressProxy:         mgr.explicitOrOSProxy,
		AllowedMCPHosts:     mgr.allowedMCPHosts,
		AllowedWebhookHosts: mgr.allowedWebhookHosts,
		AllowedMediaHosts:   mgr.allowedMediaHosts,
		Lifecycle:           ctx,
	})
	rt := &PluginRuntime{
		Manager: mgr,
		Admin:   mgr,
		Handler: handler,
		Config:  cfg,
	}
	// 异步清理异常退出遗留的 Camoufox 隔离临时 profile 目录
	go func() {
		_, _ = camoufoxnative.CleanupStaleProfiles()
	}()
	if cfg.AutoStart {
		go func() {
			_ = rt.EnsureRunning(ctx)
		}()
	}
	return rt, nil
}

func (manager *runtimeManager) allowedMCPHosts() string {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return manager.activeManagement.AllowedMCPHosts
}

func (manager *runtimeManager) allowedWebhookHosts() string {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return manager.activeManagement.AllowedWebhookHosts
}

func (manager *runtimeManager) allowedMediaHosts() string {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return manager.activeManagement.AllowedMediaHosts
}

// PublicHandler returns the HTTP handler for OpenAI, Responses, Anthropic, and Gemini endpoints.
func (rt *PluginRuntime) PublicHandler() http.Handler {
	return rt.Handler
}

// Close stops and releases the runtime.
func (rt *PluginRuntime) Close() error {
	if rt == nil || rt.Manager == nil {
		return nil
	}
	return rt.Manager.Close()
}

// SetFirstEventHedge updates first-event hedge threshold and target models on trackedService.
func (service *trackedService) SetFirstEventHedge(firstEventHedge, firstEventHedgeModels string) {
	if service == nil {
		return
	}
	policy := service.currentFirstEventPolicy()
	policy.hedgeAuto, policy.hedgeAfter, _ = config.ParseFirstEventHedge(firstEventHedge)
	policy.hedgeModels = config.ModelList(firstEventHedgeModels)
	service.firstEventPolicy.Store(&policy)
}

// SetFirstEventTimeout updates first-event timeout on trackedService.
func (service *trackedService) SetFirstEventTimeout(firstEventTimeout string) {
	if service == nil {
		return
	}
	policy := service.currentFirstEventPolicy()
	policy.firstEventTimeout, _ = config.ParseFirstEventTimeout(firstEventTimeout)
	service.firstEventPolicy.Store(&policy)
}

// HedgeSettings returns the active first-event hedge settings on the underlying trackedService.
func (rt *PluginRuntime) HedgeSettings() (bool, time.Duration, []string) {
	if rt == nil || rt.Manager == nil {
		return false, 0, nil
	}
	rt.Manager.mu.RLock()
	cur := rt.Manager.current
	rt.Manager.mu.RUnlock()
	if cur == nil {
		return false, 0, nil
	}
	ts, ok := cur.service.(*trackedService)
	if !ok || ts == nil {
		return false, 0, nil
	}
	policy := ts.currentFirstEventPolicy()
	return policy.hedgeAuto, policy.hedgeAfter, append([]string(nil), policy.hedgeModels...)
}

// WarmWorkerTarget returns the prewarm worker target configured on the underlying worker manager.
func (rt *PluginRuntime) WarmWorkerTarget() int {
	if rt == nil || rt.Manager == nil {
		return 0
	}
	rt.Manager.mu.RLock()
	cur := rt.Manager.current
	rt.Manager.mu.RUnlock()
	if cur == nil {
		return 0
	}
	ts, ok := cur.service.(*trackedService)
	if !ok || ts == nil || ts.workers == nil {
		return 0
	}
	if target := ts.workers.warmLimit(); target > 0 {
		return target
	}
	return ts.workers.PrewarmTarget()
}

// MaxRegenerations returns the active max_regenerations setting on the underlying PooledService or runtime config.
func (rt *PluginRuntime) MaxRegenerations() int {
	if rt == nil || rt.Manager == nil {
		return config.DefaultMaxRegenerations
	}
	rt.Manager.mu.RLock()
	cur := rt.Manager.current
	fallback := rt.Config.MaxRegenerations
	rt.Manager.mu.RUnlock()
	if cur != nil {
		if ts, ok := cur.service.(*trackedService); ok && ts != nil {
			if pooled, ok := ts.service.(*aistudio.PooledService); ok && pooled != nil {
				if v := pooled.EffectiveMaxRegenerations(); v != nil {
					return *v
				}
			}
		}
	}
	return fallback
}

// ApplyLiveConfig applies updated routing, channel, capacity, hedge, and model mapping settings to an active PluginRuntime without dropping active requests or warm workers.
func (rt *PluginRuntime) ApplyLiveConfig(cfg config.Config) {
	if rt == nil || rt.Manager == nil {
		return
	}
	rt.Manager.mu.Lock()
	rt.Config = cfg
	rt.Manager.activeManagement = cfg
	if rt.Manager.overrides.authStates != nil {
		authStates := cfg.AuthStates
		rt.Manager.overrides.authStates = &authStates
	}
	if rt.Manager.overrides.proxy != nil {
		proxy := cfg.Proxy
		rt.Manager.overrides.proxy = &proxy
	}
	cur := rt.Manager.current
	var adaptiveLogin *aistudio.AdaptiveLoginDriver
	var ra *runtimeAdmin
	var prevGlobalProxy string
	if cur != nil {
		// 仅保留与当前已建实例强绑定的结构性字段（AuthStates、WAABackend），
		// 这样修改数据目录或 WAA 后端后手动重启服务仍会触发 lifecycle.go 的实例重建。
		updatedCurCfg := cfg
		updatedCurCfg.AuthStates = cur.config.AuthStates
		updatedCurCfg.WAABackend = cur.config.WAABackend
		cur.config = updatedCurCfg
		if adminInst, ok := cur.admin.(*runtimeAdmin); ok && adminInst != nil {
			ra = adminInst
			prevGlobalProxy = ra.currentGlobalProxy()
			ra.setConfig(updatedCurCfg)
			if drv, ok := ra.login.(*aistudio.AdaptiveLoginDriver); ok {
				adaptiveLogin = drv
			}
		}
	}
	rt.Manager.mu.Unlock()
	if adaptiveLogin != nil {
		adaptiveLogin.UpdateConfig(cfg.LoginBrowser, cfg.CamoufoxPath, camoufoxSearchDirsForConfig(cfg))
	}
	if cur == nil || cur.service == nil {
		return
	}
	cur.service.ApplyCapacity(
		cfg.WarmWorkerLimit,
		cfg.MaxActiveWorkers,
		cfg.WarmStartupConcurrency,
		cfg.PerAccountConcurrency,
	)
	if ts, ok := cur.service.(*trackedService); ok && ts != nil {
		ts.ApplyHotConfig(cfg)
		proxyList, globalProxy, _, _ := resolveProxyConfig(cfg.Proxy)
		if err := ts.setSharedGlobalProxy(globalProxy); err != nil && ts.requests != nil {
			ts.requests.log("service", "WARN", "热重载全局代理失败", "error", err)
		}
		if ra != nil && ra.proxies != nil {
			if changed, err := ra.proxies.SetProxies(prevGlobalProxy, proxyList); err != nil {
				if ts.requests != nil {
					ts.requests.log("service", "WARN", "热重载代理池失败", "error", err)
				}
			} else if len(changed) > 0 {
				ra.rebindAccounts(changed)
			}
		}
		accounts := apiKeyAccounts(cfg.ProxyAPIKey, cfg.APIKeyAccounts)
		cur.service.SetAPIKeyAccounts(accounts)
		rt.Manager.setAPIKey(cfg.ProxyAPIKey, accounts)
		rt.Manager.settings.Store(requestSettingsOf(cfg))
		if pooled, ok := ts.service.(*aistudio.PooledService); ok && pooled != nil {
			pooled.SetMaxRegenerations(cfg.MaxRegenerations)
		}
		if ts.pool != nil {
			ts.pool.SetRoutingStrategy(cfg.RoutingStrategy)
			ts.pool.SetAccountOrder(accountOrder(cfg.AccountOrder))
			ts.pool.SetModelChannels(modelChannels(cfg.ModelChannels))
			ts.pool.SetModelAccounts(modelAccounts(cfg.ModelAccounts))
			ts.pool.SetAssistantEnabled(cfg.EnableAssistantModels)
			ts.pool.SetGenerateContentAccounts(config.AccountList(cfg.GenerateContentAccounts))
			if cfg.BuildChatModels && cfg.EnableAssistantModels {
				ts.pool.SetBuildChatAccounts(config.AccountList(cfg.BuildChatAccounts))
			} else {
				ts.pool.SetBuildChatAccounts(nil)
			}
		}
		cur.service.ApplyChannelsAndHidden(cfg)
	}
}

// EnsureRunning starts the generation service if it is currently STOPPED and at least one account exists.
func (rt *PluginRuntime) EnsureRunning(ctx context.Context) error {
	rt.Manager.mu.RLock()
	state := rt.Manager.current.service.State()
	admin := rt.Manager.current.admin
	rt.Manager.mu.RUnlock()
	if state == "RUNNING" || state == "LAUNCHING" {
		return nil
	}
	if pool := rt.Pool(); pool != nil {
		if len(pool.EnabledAccounts()) == 0 {
			return aistudio.ErrNoEligibleAccount
		}
	}
	_, err := admin.StartService(ctx)
	return err
}

// Pool returns the current AccountPool.
func (rt *PluginRuntime) Pool() *aistudio.AccountPool {
	rt.Manager.mu.RLock()
	defer rt.Manager.mu.RUnlock()
	if ts, ok := rt.Manager.current.service.(*trackedService); ok {
		return ts.pool
	}
	return nil
}

// Store returns the current AccountStore.
func (rt *PluginRuntime) Store() *aistudio.AccountStore {
	rt.Manager.mu.RLock()
	defer rt.Manager.mu.RUnlock()
	if ra, ok := rt.Manager.current.admin.(*runtimeAdmin); ok {
		return ra.store
	}
	return nil
}

// RefreshAccountModels refreshes or loads the live model catalog for a single account.
func (rt *PluginRuntime) RefreshAccountModels(ctx context.Context, accountID string) ([]aistudio.Model, error) {
	rt.Manager.mu.RLock()
	ts, _ := rt.Manager.current.service.(*trackedService)
	rt.Manager.mu.RUnlock()
	if ts == nil {
		return nil, aistudio.ErrNoEligibleAccount
	}
	return ts.syncAccountModels(ctx, accountID)
}

// CachedModels returns the currently cached models across accounts.
func (rt *PluginRuntime) CachedModels() []aistudio.Model {
	rt.Manager.mu.RLock()
	ts, _ := rt.Manager.current.service.(*trackedService)
	rt.Manager.mu.RUnlock()
	if ts == nil {
		return nil
	}
	return ts.catalog.CachedModels()
}

// RecentLogs returns recent runtime logs.
func (rt *PluginRuntime) RecentLogs() []api.AdminLog {
	return rt.RecentLogsLimited(0)
}

// RecentLogsLimited returns at most the latest limit runtime logs (all when limit <= 0).
func (rt *PluginRuntime) RecentLogsLimited(limit int) []api.AdminLog {
	if rt == nil || rt.Manager == nil || rt.Manager.requests == nil {
		return nil
	}
	rt.Manager.requests.mu.Lock()
	defer rt.Manager.requests.mu.Unlock()
	logs := rt.Manager.requests.logs
	if limit > 0 && len(logs) > limit {
		logs = logs[len(logs)-limit:]
	}
	return append([]api.AdminLog(nil), logs...)
}

// LoginBrowserStatus returns the active login browser strategy and detected local Camoufox / Chrome capabilities.
func (rt *PluginRuntime) LoginBrowserStatus(useCache bool) aistudio.LoginBrowserStatus {
	if rt != nil && rt.Manager != nil {
		rt.Manager.mu.RLock()
		cur := rt.Manager.current
		cfg := rt.Config
		rt.Manager.mu.RUnlock()
		if cur != nil {
			if ra, ok := cur.admin.(*runtimeAdmin); ok && ra != nil {
				if drv, ok := ra.login.(*aistudio.AdaptiveLoginDriver); ok && drv != nil {
					return drv.Status(useCache)
				}
			}
		}
		return aistudio.ResolveLoginBrowserStatus(cfg.LoginBrowser, cfg.CamoufoxPath, camoufoxSearchDirsForConfig(cfg), useCache)
	}
	return aistudio.ResolveLoginBrowserStatus(config.LoginBrowserAuto, "", nil, useCache)
}

// SetLogHook installs or clears a callback receiving runtime log entries in place of raw stderr slog output.
func (rt *PluginRuntime) SetLogHook(fn func(api.AdminLog)) {
	if rt == nil || rt.Manager == nil || rt.Manager.requests == nil {
		return
	}
	if fn == nil {
		rt.Manager.requests.logHook.Store(nil)
		return
	}
	rt.Manager.requests.logHook.Store(&fn)
}

// SetAccountModelsSyncedHook installs or clears a callback invoked when an account's model catalog finishes syncing.
// Passing an empty accountID signals that multiple accounts may have updated catalogs.
func (rt *PluginRuntime) SetAccountModelsSyncedHook(fn func(accountID string)) {
	if rt == nil || rt.Manager == nil || rt.Manager.requests == nil {
		return
	}
	if fn == nil {
		rt.Manager.requests.modelsSyncedHook.Store(nil)
		return
	}
	rt.Manager.requests.modelsSyncedHook.Store(&fn)
}
