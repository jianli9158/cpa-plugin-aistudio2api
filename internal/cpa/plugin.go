package cpa

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/app"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
	"github.com/Mag1cFall/AIStudio2API/internal/pluginabi"
	"github.com/Mag1cFall/AIStudio2API/internal/pluginapi"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/mozjs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type HostCallFunc func(method string, payload []byte) ([]byte, error)

type Plugin struct {
	mu              sync.RWMutex
	ctx             context.Context
	cancel          context.CancelFunc
	pluginCfg       PluginConfig
	appCfg          config.Config
	modelMappings   []config.ModelAlias
	modelGroups     []config.ModelGroup
	hiddenModels    map[string]bool
	runtime         *app.PluginRuntime
	hostCall        HostCallFunc
	loginStateMu    sync.Mutex
	loginStates     map[string]*loginSessionState
	excludedMu      sync.RWMutex
	accountExcluded map[string][]string
	hostExcluded     map[string][]string
	hostAliases      map[string][]pluginapi.ModelAlias
	hostAuthDir      string
	resourceBasePath string
	chromeLogin      sync.Mutex
	unhealthySyncMu sync.Mutex
	unhealthySynced map[string]string
	servedModelsMu  sync.Mutex
	servedModelsSig  map[string]string
	authFileNames    map[string]string
	modelSyncMu      sync.Mutex
	modelSyncPending map[string]struct{}
	modelSyncActive  bool
	bgWG             sync.WaitGroup
	serviceStopped  atomic.Bool
	shuttingDown    atomic.Bool
	lastRegisterNs  atomic.Int64
}

type loginSessionState struct {
	CreatedAt       time.Time
	InitialAccounts map[string]struct{}
	Provider        string
	Browser         string
	Done            bool
	Account         *api.AdminAccount
	ErrorMessage    string
}

func NewPlugin(hostCall HostCallFunc) *Plugin {
	ctx, cancel := context.WithCancel(context.Background())
	return &Plugin{
		ctx:              ctx,
		cancel:           cancel,
		hostCall:         hostCall,
		loginStates:      make(map[string]*loginSessionState),
		accountExcluded:  make(map[string][]string),
		unhealthySynced:  make(map[string]string),
		servedModelsSig:  make(map[string]string),
		authFileNames:    make(map[string]string),
		modelSyncPending: make(map[string]struct{}),
	}
}

func (p *Plugin) SetHostCall(fn HostCallFunc) {
	p.mu.Lock()
	p.hostCall = fn
	p.mu.Unlock()
}

func (p *Plugin) updateHostConfig(host pluginapi.HostConfigSummary) {
	if len(host.ExcludedModels) > 0 {
		p.setHostExcludedModels(host.ExcludedModels)
	}
	if len(host.OAuthModelAlias) > 0 {
		p.setHostModelAliases(host.OAuthModelAlias)
	}
	authDir := expandTildePath(host.AuthDir)
	if authDir != "" {
		p.excludedMu.Lock()
		p.hostAuthDir = authDir
		p.excludedMu.Unlock()
	}
}

func (p *Plugin) resolveHostAuthDir() string {
	p.excludedMu.RLock()
	dir := p.hostAuthDir
	p.excludedMu.RUnlock()
	if dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".cli-proxy-api")
}

func (p *Plugin) Runtime() (*app.PluginRuntime, error) {
	if p.shuttingDown.Load() {
		return nil, fmt.Errorf("plugin is shutting down")
	}
	p.mu.RLock()
	rt := p.runtime
	p.mu.RUnlock()
	if rt != nil {
		return rt, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.shuttingDown.Load() {
		return nil, fmt.Errorf("plugin is shutting down")
	}
	if p.runtime != nil {
		return p.runtime, nil
	}
	pcfg, cfg, err := ParsePluginConfig(nil)
	if err != nil {
		return nil, err
	}
	p.pluginCfg = pcfg
	p.appCfg = cfg
	p.modelMappings, _ = config.ParseModelMapping(cfg.ModelMapping)
	p.modelGroups, _ = config.ParseModelGroups(cfg.ModelGroups)
	rt, err = app.NewPluginRuntime(p.ctx, cfg)
	if err != nil {
		return nil, err
	}
	rt.SetLogHook(p.forwardRuntimeLogToHost)
	rt.SetAccountModelsSyncedHook(p.onAccountModelsSynced)
	p.runtime = rt
	return rt, nil
}

func (p *Plugin) Config() PluginConfig {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.pluginCfg
}

func (p *Plugin) appConfigSnapshot() config.Config {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.appCfg
}

func (p *Plugin) pluginCtx() context.Context {
	p.mu.RLock()
	ctx := p.ctx
	p.mu.RUnlock()
	return ctx
}

func (p *Plugin) startRuntimeAsync(rt *app.PluginRuntime) {
	if rt == nil {
		return
	}
	p.mu.RLock()
	if p.shuttingDown.Load() || p.serviceStopped.Load() || p.ctx == nil || p.ctx.Err() != nil {
		p.mu.RUnlock()
		return
	}
	ctx := p.ctx
	p.bgWG.Add(1)
	p.mu.RUnlock()
	go func() {
		defer p.bgWG.Done()
		_ = rt.EnsureRunning(ctx)
	}()
}

func (p *Plugin) cachedModelMappings() []config.ModelAlias {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.modelMappings
}

func (p *Plugin) cachedModelGroups() []config.ModelGroup {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.modelGroups
}

type rpcLifecycleRequest struct {
	ConfigYAML    []byte `json:"config_yaml"`
	SchemaVersion uint32 `json:"schema_version"`
}

type rpcRegistration struct {
	SchemaVersion uint32             `json:"schema_version"`
	Metadata      pluginapi.Metadata `json:"metadata"`
	Capabilities  rpcCapabilities    `json:"capabilities"`
}

type rpcCapabilities struct {
	ModelProvider             bool                         `json:"model_provider"`
	AuthProvider              bool                         `json:"auth_provider"`
	Scheduler                 bool                         `json:"scheduler"`
	SchedulerAcrossPriorities bool                         `json:"scheduler_across_priorities,omitempty"`
	ModelRouter               bool                         `json:"model_router"`
	Executor               bool                         `json:"executor"`
	ExecutorModelScope     pluginapi.ExecutorModelScope `json:"executor_model_scope"`
	ExecutorInputFormats   []string                     `json:"executor_input_formats,omitempty"`
	ExecutorOutputFormats  []string                     `json:"executor_output_formats,omitempty"`
	RequestLifecyclePlugin bool                         `json:"request_lifecycle_plugin"`
	CommandLinePlugin      bool                         `json:"command_line_plugin"`
	ManagementAPI          bool                         `json:"management_api"`
	QuotaProvider          bool                         `json:"quota_provider"`
}

func (p *Plugin) HandleMethod(method string, raw []byte) (any, error) {
	switch method {
	case pluginabi.MethodPluginRegister:
		return p.handleRegister(raw)
	case pluginabi.MethodPluginReconfigure, "plugin.reload":
		return p.handleReload(raw)
	case pluginabi.MethodPluginQuiesce:
		return p.handleQuiesce()
	case pluginabi.MethodPluginShutdown:
		return p.handleShutdown()

	// Auth Provider
	case pluginabi.MethodAuthIdentifier:
		return p.handleAuthIdentifier()
	case pluginabi.MethodAuthParse:
		return p.handleAuthParse(raw)
	case pluginabi.MethodAuthLoginStart:
		return p.handleAuthLoginStart(raw)
	case pluginabi.MethodAuthLoginPoll:
		return p.handleAuthLoginPoll(raw)
	case pluginabi.MethodAuthRefresh:
		return p.handleAuthRefresh(raw)

	// Model Provider & Router
	case pluginabi.MethodModelStatic:
		return p.handleModelStatic(raw)
	case pluginabi.MethodModelForAuth:
		return p.handleModelForAuth(raw)
	case pluginabi.MethodModelRoute:
		return p.handleModelRoute(raw)

	// Executor
	case pluginabi.MethodExecutorIdentifier:
		return p.handleExecutorIdentifier()
	case pluginabi.MethodExecutorExecute:
		return p.handleExecutorExecute(raw)
	case pluginabi.MethodExecutorExecuteStream:
		return p.handleExecutorExecuteStream(raw)
	case pluginabi.MethodExecutorCountTokens:
		return p.handleExecutorCountTokens(raw)
	case pluginabi.MethodExecutorHTTPRequest:
		return p.handleExecutorHTTPRequest(raw)

	// Scheduler & Request Lifecycle & Quota
	case pluginabi.MethodSchedulerPick:
		return p.handleSchedulerPick(raw)
	case pluginabi.MethodRequestComplete:
		return p.handleRequestComplete(raw)
	case pluginabi.MethodQuotaIdentifier:
		return p.handleQuotaIdentifier()
	case pluginabi.MethodQuotaDescribe:
		return p.handleQuotaDescribe()
	case pluginabi.MethodQuotaFetch:
		return p.handleQuotaFetch(raw)
	case pluginabi.MethodQuotaReset:
		return p.handleQuotaReset(raw)

	// CLI & Management API
	case pluginabi.MethodCommandLineRegister:
		return p.handleCLIRegister()
	case pluginabi.MethodCommandLineExecute:
		return p.handleCLIRun(raw)
	case pluginabi.MethodManagementRegister:
		return p.handleManagementRegister(raw)
	case pluginabi.MethodManagementHandle:
		return p.handleManagementHandle(raw)

	default:
		return nil, pluginabi.NewError("unsupported_method", fmt.Sprintf("unsupported plugin method %s", method), 501)
	}
}

func (p *Plugin) handleRegister(raw []byte) (any, error) {
	var req rpcLifecycleRequest
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &req)
	}
	if err := p.applyConfig(req.ConfigYAML, false); err != nil {
		return nil, err
	}
	return p.registrationPayload(), nil
}

func (p *Plugin) registrationPayload() rpcRegistration {
	return rpcRegistration{
		SchemaVersion: pluginabi.SchemaVersion,
		Metadata: pluginapi.Metadata{
			Name:             PluginID,
			Version:          PluginVersion,
			Author:           "jianli9158 (Upstream: Mag1cFall)",
			GitHubRepository: "https://github.com/jianli9158/cpa-plugin-aistudio2api",
			Logo:             "https://www.gstatic.com/lamda/images/gemini_sparkle_v002_d4735304ff6292a690345.svg",
			ConfigFields: []pluginapi.ConfigField{
				{
					Name:        "waa_backend",
					Type:        pluginapi.ConfigFieldTypeEnum,
					Default:     "spidermonkey",
					EnumValues:  []string{"spidermonkey"},
					Description: "BotGuard WAA 证明运行引擎（进程内 SpiderMonkey VM）",
				},
				{
					Name:        "login_browser",
					Type:        pluginapi.ConfigFieldTypeEnum,
					Default:     "auto",
					EnumValues:  []string{"auto", "camoufox", "chrome"},
					Description: "隔离登录浏览器策略：auto 优先自动识别本机 Camoufox 做指纹隔离，未检测到或启动失败时回退 Chrome（绝不自动下载）",
				},
				{
					Name:        "camoufox_path",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "",
					Description: "可选：手动指定本机已安装的 Camoufox 可执行文件、安装目录或 macOS .app 路径（留空则自动探测）",
				},
				{
					Name:        "data_dir",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "~/.aistudio2api",
					Description: "存放 AI Studio 账户凭据、WAA 解释器缓存与模型目录的数据目录",
				},
				{
					Name:        "proxy",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "",
					Description: "可选的 HTTP/SOCKS5 代理地址，用于 Google AI Studio 上游流量",
				},
				{
					Name:        "warm_workers",
					Type:        pluginapi.ConfigFieldTypeInteger,
					Default:     2,
					Description: "常驻就绪的 WAA 预热工作线程数",
				},
				{
					Name:        "max_active_workers",
					Type:        pluginapi.ConfigFieldTypeInteger,
					Default:     5,
					Description: "最大并发活跃 WAA 工作线程数",
				},
				{
					Name:        "per_account_concurrency",
					Type:        pluginapi.ConfigFieldTypeInteger,
					Default:     2,
					Description: "每个 AI Studio 账户的最大并发生成请求数",
				},
				{
					Name:        "route_unprefixed_models",
					Type:        pluginapi.ConfigFieldTypeBoolean,
					Default:     true,
					Description: "存在可用账户时自动路由无前缀的 AI Studio 模型（Playground 与 Build 通道）",
				},
				{
					Name:        "search_model_aliases",
					Type:        pluginapi.ConfigFieldTypeBoolean,
					Default:     true,
					Description: "仅为支持 Google 搜索的主力 Gemini 对话模型注册 -search 快捷型号（不含生图、Agent、Lite、Gemma、-latest 等非主力模型）",
				},
				{
					Name:        "enable_assistant_models",
					Type:        pluginapi.ConfigFieldTypeBoolean,
					Default:     false,
					Description: "是否启用高风控的 -build 写代码助手模型（Google 对频繁代码/命令操作的 Applet 易触发封禁限制，默认禁用）",
				},
				{
					Name:        "sync_auth_files",
					Type:        pluginapi.ConfigFieldTypeBoolean,
					Default:     true,
					Description: "自动将导入的 AI Studio 账户凭据同步至 CLIProxyAPI 凭据目录",
				},
				{
					Name:        "max_regenerations",
					Type:        pluginapi.ConfigFieldTypeInteger,
					Default:     3,
					Description: "异常结束、流中断或流尾 5xx 时同轮重新生成的最大次数（0 表示禁用重试）",
				},
				{
					Name:        "youtube_links_processing",
					Type:        pluginapi.ConfigFieldTypeEnum,
					Default:     config.YouTubeLinksProcessingDefault,
					EnumValues:  []string{config.YouTubeLinksProcessingDefault, config.YouTubeLinksProcessingAgentic},
					Description: "YouTube 链接转换出的视频处理方式（default 与官网默认一致 / agentic 在支持的模型上使用 AGENTIC）",
				},
				{
					Name:        "fake_stream",
					Type:        pluginapi.ConfigFieldTypeBoolean,
					Default:     false,
					Description: "伪流式响应：在上游生成完整响应后，再以流式事件分块推送给客户端",
				},
				{
					Name:        "model_aliases",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "",
					Description: "英文逗号分隔的模型别名映射（例如 my-pro:gemini-3.1-pro-preview,my-flash:gemini-3.8-flash）",
				},
				{
					Name:        "model_groups",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "",
					Description: "英文逗号分隔的模型组（格式 组名:模型1|模型2，同一账号按顺序用完再换号，例如 smart:gemini-3.1-pro-preview|gemini-3.8-flash）",
				},
				{
					Name:        "account_order",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "",
					Description: "fill-first 策略下优先选用的账户顺序（英文逗号或空格分隔的账户邮箱 ID）",
				},
				{
					Name:        "model_accounts",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "",
					Description: "英文逗号分隔的模型绑定账户映射（例如 gemini-3.1-pro-preview:a@gmail.com|b@gmail.com）",
				},
				{
					Name:        "allowed_mcp_hosts",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "",
					Description: "英文逗号分隔的受信任 MCP 服务器主机/源白名单（默认留空禁用宿主侧 MCP 连接，例如 mcp.example.com,*.trusted.example.com；始终禁止内网/回环/链路本地 IP）",
				},
				{
					Name:        "allowed_webhook_hosts",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "",
					Description: "英文逗号分隔的受信任后台交互 Webhook 主机/源白名单（默认留空禁用 Webhook 出站投递；始终禁止重定向与非公网 IP）",
				},
				{
					Name:        "allowed_media_hosts",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "",
					Description: "英文逗号分隔的远程媒体 URL 下载白名单（留空默认允许公网域名，填 none/off 禁用全部远程媒体下载；始终禁止字面量私网/回环 IP 与本地保留域名）",
				},
				{
					Name:        "first_event_timeout",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "45",
					Description: "单次尝试等待上游首个事件的超时时间（默认 45 秒，自动豁免 Deep Research 等后台/Agent 任务；填 off 表示不限制，或填写正整数秒；超时后自动换号重试）",
				},
				{
					Name:        "reply_tool",
					Type:        pluginapi.ConfigFieldTypeBoolean,
					Default:     false,
					Description: "For SillyTavern：启用内部 final 回复工具交付正文，减轻长对话/角色扮演流式截断",
				},
				{
					Name:        "user_message_rewrite",
					Type:        pluginapi.ConfigFieldTypeEnum,
					Default:     "off",
					EnumValues:  []string{"off", "traditional", "martian"},
					Description: "For SillyTavern：发送前改写用户消息文字（off 关闭 / traditional 简转繁 / martian 火星文），并要求模型默认以简体中文回复",
				},
				{
					Name:        "thinking_guard",
					Type:        pluginapi.ConfigFieldTypeBoolean,
					Default:     false,
					Description: "For SillyTavern：引导思考阶段保持简洁抽象不复述敏感词并将思考上限收敛到低档，减轻思考阶段触发过滤截断",
				},
				{
					Name:        "account_switch_interval",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "off",
					Description: "同一请求内换号前的最短等待间隔（off 表示立即换号，或填写正整数秒，如 3）",
				},
				{
					Name:        "max_quota_switches",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "off",
					Description: "同一请求因额度耗尽触发换号的最大次数上限（off 表示不限制，0 表示不换号，或填写正整数）",
				},
				{
					Name:        "max_high_demand_switches",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "shared",
					Description: "上游返回 503 高负载时的换号上限（shared 与其他失败共用 max_account_switches，0 表示不换号，或填写正整数）",
				},
				{
					Name:        "output_continuation_step",
					Type:        pluginapi.ConfigFieldTypeInteger,
					Default:     32768,
					Description: "长输出自动续写每轮上限的 token 数（1 ~ 1048576，默认 32768 与官网一致）",
				},
				{
					Name:        "file_sharing",
					Type:        pluginapi.ConfigFieldTypeBoolean,
					Default:     false,
					Description: "是否允许将上传到 Drive 的文件与生成的视频设为知道链接的任何人可查看（默认关闭）",
				},
				{
					Name:        "hide_models",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "",
					Description: "不在公开 API 中提供的目录模型 ID（英文逗号分隔；被隐藏的模型不出现在 /v1/models，请求时返回 404）",
				},
				{
					Name:        "generate_content_accounts",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "",
					Description: "被 Google 迁移到任务接口（Interactions）的模型仍沿用旧 GenerateContent 发送方式的账户 ID（英文逗号分隔）",
				},
				{
					Name:        "build_chat_protocol",
					Type:        pluginapi.ConfigFieldTypeEnum,
					Default:     "auto",
					EnumValues:  []string{"auto", "agency", "legacy"},
					Description: "-build 写代码助手对话模型使用的上游协议（auto 按账户页面标志自动选择 / agency 新版多轮工具流式协议 / legacy 旧版协议）",
				},
				{
					Name:        "build_chat_accounts",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "",
					Description: "专用于 -build 对话模型的账户 ID（英文逗号分隔；留空时与常规模型共用全部账户）",
				},
			},
		},
		Capabilities: rpcCapabilities{
			ModelProvider:             true,
			AuthProvider:              true,
			Scheduler:                 true,
			SchedulerAcrossPriorities: true,
			ModelRouter:               true,
			Executor:           true,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
			ExecutorInputFormats: []string{
				"chat-completions",
				"responses",
				"anthropic",
				"gemini",
			},
			ExecutorOutputFormats: []string{
				"chat-completions",
				"responses",
				"anthropic",
				"gemini",
			},
			RequestLifecyclePlugin: false,
			CommandLinePlugin:      true,
			ManagementAPI:          true,
			QuotaProvider:          true,
		},
	}
}

func (p *Plugin) handleReload(raw []byte) (any, error) {
	var req rpcLifecycleRequest
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &req)
	}
	if err := p.applyConfig(req.ConfigYAML, true); err != nil {
		return nil, err
	}
	return p.registrationPayload(), nil
}

func (p *Plugin) applyConfig(configYAML []byte, isReload bool) error {
	pcfg, cfg, err := ParsePluginConfig(configYAML)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.shuttingDown.Store(false)
	p.pluginCfg = pcfg
	p.appCfg = cfg
	p.modelMappings, _ = config.ParseModelMapping(cfg.ModelMapping)
	p.modelGroups, _ = config.ParseModelGroups(cfg.ModelGroups)
	p.hiddenModels = buildHiddenModelSet(cfg.HideModels)
	p.lastRegisterNs.Store(time.Now().UnixNano())
	p.serviceStopped.Store(false)
	rt := p.runtime
	if rt == nil {
		var rtErr error
		rt, rtErr = app.NewPluginRuntime(p.ctx, cfg)
		if rtErr != nil {
			p.mu.Unlock()
			return rtErr
		}
		rt.SetLogHook(p.forwardRuntimeLogToHost)
		rt.SetAccountModelsSyncedHook(p.onAccountModelsSynced)
		p.runtime = rt
	} else {
		rt.ApplyLiveConfig(cfg)
	}
	p.mu.Unlock()
	if isReload && boolOrDefault(pcfg.SyncAuthFiles, true) && rt != nil && !p.serviceStopped.Load() {
		p.setHostAuthFilesDisabled(rt, false)
	}
	return nil
}

func (p *Plugin) handleQuiesce() (any, error) {
	p.serviceStopped.Store(true)
	p.mu.RLock()
	rt := p.runtime
	syncAuth := boolOrDefault(p.pluginCfg.SyncAuthFiles, true)
	p.mu.RUnlock()
	if rt != nil {
		_, _ = rt.Admin.StopService(p.pluginCtx())
	}
	if syncAuth && rt != nil {
		p.setHostAuthFilesDisabled(rt, true)
	}
	return struct{}{}, nil
}

func (p *Plugin) handleShutdown() (any, error) {
	p.mu.Lock()
	p.shuttingDown.Store(true)
	p.serviceStopped.Store(true)
	rt := p.runtime
	syncAuth := boolOrDefault(p.pluginCfg.SyncAuthFiles, true)
	p.runtime = nil
	p.modelMappings = nil
	p.modelGroups = nil
	p.hiddenModels = nil
	cancel := p.cancel
	p.ctx, p.cancel = context.WithCancel(context.Background())
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	p.loginStateMu.Lock()
	clear(p.loginStates)
	p.loginStateMu.Unlock()
	p.excludedMu.Lock()
	clear(p.accountExcluded)
	clear(p.hostExcluded)
	clear(p.hostAliases)
	p.hostAuthDir = ""
	p.resourceBasePath = ""
	p.excludedMu.Unlock()
	p.unhealthySyncMu.Lock()
	clear(p.unhealthySynced)
	p.unhealthySyncMu.Unlock()
	p.servedModelsMu.Lock()
	clear(p.servedModelsSig)
	clear(p.authFileNames)
	p.servedModelsMu.Unlock()
	if syncAuth && rt != nil {
		p.setHostAuthFilesDisabled(rt, true)
	}
	if rt != nil {
		rt.SetAccountModelsSyncedHook(nil)
		_ = rt.Close()
	}
	p.bgWG.Wait()
	mozjs.ClearStencilCache()
	return struct{}{}, nil
}

func (p *Plugin) callHost(method string, req any) (json.RawMessage, error) {
	p.mu.RLock()
	fn := p.hostCall
	p.mu.RUnlock()
	if fn == nil {
		return nil, fmt.Errorf("host callback is unavailable")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	raw, err := fn(method, payload)
	if err != nil {
		return nil, err
	}
	var env pluginabi.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("decode host envelope for %s: %w", method, err)
	}
	if !env.OK {
		if env.Error != nil {
			return nil, env.Error
		}
		return nil, fmt.Errorf("host callback %s failed", method)
	}
	return env.Result, nil
}

func (p *Plugin) logHost(callbackID, level, message string, fields map[string]string) {
	req := map[string]any{
		"host_callback_id": strings.TrimSpace(callbackID),
		"level":            level,
		"message":          message,
		"fields":           fields,
	}
	_, _ = p.callHost(pluginabi.MethodHostLog, req)
}

func (p *Plugin) forwardRuntimeLogToHost(entry api.AdminLog) {
	if p.shuttingDown.Load() {
		return
	}
	lvl := strings.ToUpper(strings.TrimSpace(entry.Level))
	if lvl != "WARN" && lvl != "ERROR" {
		return
	}
	p.mu.RLock()
	hasHost := p.hostCall != nil
	p.mu.RUnlock()
	if !hasHost {
		return
	}
	fields := make(map[string]string, len(entry.Fields)+5)
	if entry.Source != "" {
		fields["source"] = entry.Source
	}
	if entry.Event != "" {
		fields["event"] = entry.Event
	}
	if entry.Request != nil {
		if entry.Request.Model != "" {
			fields["model"] = entry.Request.Model
		}
		if entry.Request.Status > 0 {
			fields["status"] = fmt.Sprintf("%d", entry.Request.Status)
		}
		if entry.Request.Error != "" {
			fields["error"] = entry.Request.Error
		}
	}
	for _, f := range entry.Fields {
		if f.Key != "" {
			fields[f.Key] = f.Value
		}
	}
	p.logHost("", strings.ToLower(lvl), entry.Message, fields)
}
