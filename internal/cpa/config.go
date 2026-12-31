package cpa

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/config"
	"gopkg.in/yaml.v3"
)

func expandTildePath(raw string) string {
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

const (
	PluginID      = "aistudio2api"
	PluginVersion = "1.5.1"
	ProviderID    = "aistudio2api"
)

// PluginConfig defines the YAML/JSON configuration under plugins.configs.aistudio2api in CLIProxyAPI's config.yaml.
type PluginConfig struct {
	DataDir                string        `json:"data_dir" yaml:"data_dir"`
	AccountsDir            string        `json:"accounts_dir" yaml:"accounts_dir"`
	Proxy                  string        `json:"proxy" yaml:"proxy"`
	WAABackend             string        `json:"waa_backend" yaml:"waa_backend"`
	LoginBrowser           string        `json:"login_browser" yaml:"login_browser"`
	CamoufoxPath           string        `json:"camoufox_path" yaml:"camoufox_path"`
	WarmWorkers            *int          `json:"warm_workers" yaml:"warm_workers"`
	MaxActiveWorkers       *int          `json:"max_active_workers" yaml:"max_active_workers"`
	WarmStartupConc        *int          `json:"warm_startup_concurrency" yaml:"warm_startup_concurrency"`
	PerAccountConcurrency  *int          `json:"per_account_concurrency" yaml:"per_account_concurrency"`
	UpstreamChannels       []string      `json:"upstream_channels" yaml:"upstream_channels"`
	ModelChannels          string        `json:"model_channels" yaml:"model_channels"`
	RoutingStrategy        string        `json:"routing_strategy" yaml:"routing_strategy"`
	AccountOrder           string        `json:"account_order" yaml:"account_order"`
	MaxAccountSwitches     *int          `json:"max_account_switches" yaml:"max_account_switches"`
	AccountSwitchInterval  string        `json:"account_switch_interval" yaml:"account_switch_interval"`
	MaxQuotaSwitches       string        `json:"max_quota_switches" yaml:"max_quota_switches"`
	MaxHighDemandSwitches  string        `json:"max_high_demand_switches" yaml:"max_high_demand_switches"`
	MaxRegenerations       *int          `json:"max_regenerations" yaml:"max_regenerations"`
	ModelAccounts          string        `json:"model_accounts" yaml:"model_accounts"`
	ModelAliases           string        `json:"model_aliases" yaml:"model_aliases"`
	ModelMapping           string        `json:"model_mapping,omitempty" yaml:"model_mapping,omitempty"`
	ModelGroups            string        `json:"model_groups" yaml:"model_groups"`
	BuildNativeNonstream   *bool         `json:"build_native_nonstream" yaml:"build_native_nonstream"`
	NonstreamKeepalive     *bool         `json:"nonstream_keepalive" yaml:"nonstream_keepalive"`
	FakeStream             *bool         `json:"fake_stream" yaml:"fake_stream"`
	StripThoughtSignatures *bool         `json:"strip_thought_signatures" yaml:"strip_thought_signatures"`
	YouTubeLinks           *bool         `json:"youtube_links" yaml:"youtube_links"`
	YouTubeLinksProcessing string        `json:"youtube_links_processing" yaml:"youtube_links_processing"`
	FileSharing            *bool         `json:"file_sharing" yaml:"file_sharing"`
	FileSharingUploads     *bool         `json:"file_sharing_uploads" yaml:"file_sharing_uploads"`
	FileSharingVideos      *bool         `json:"file_sharing_videos" yaml:"file_sharing_videos"`
	FirstEventHedge        string        `json:"first_event_hedge" yaml:"first_event_hedge"`
	FirstEventHedgeModels  string        `json:"first_event_hedge_models" yaml:"first_event_hedge_models"`
	FirstEventTimeout      string        `json:"first_event_timeout" yaml:"first_event_timeout"`
	SearchModelAliases     *bool         `json:"search_model_aliases" yaml:"search_model_aliases"`
	DiscoverHiddenModels   *bool         `json:"discover_hidden_models" yaml:"discover_hidden_models"`
	GoogleSearch           *bool         `json:"google_search" yaml:"google_search"`
	EnableAssistantModels  *bool         `json:"enable_assistant_models" yaml:"enable_assistant_models"`
	BuildChatModels        *bool         `json:"build_chat_models" yaml:"build_chat_models"`
	HideModels             string        `json:"hide_models" yaml:"hide_models"`
	GenerateContentAccounts string       `json:"generate_content_accounts" yaml:"generate_content_accounts"`
	BuildChatProtocol       string        `json:"build_chat_protocol" yaml:"build_chat_protocol"`
	BuildChatAccounts       string        `json:"build_chat_accounts" yaml:"build_chat_accounts"`
	ContinuationRewrite    *bool         `json:"continuation_rewrite" yaml:"continuation_rewrite"`
	ContinuationPrompt     string        `json:"continuation_prompt" yaml:"continuation_prompt"`
	OutputContinuationStep *int          `json:"output_continuation_step" yaml:"output_continuation_step"`
	ReplyTool              *bool         `json:"reply_tool" yaml:"reply_tool"`
	UserMessageRewrite     string        `json:"user_message_rewrite" yaml:"user_message_rewrite"`
	ThinkingGuard          *bool         `json:"thinking_guard" yaml:"thinking_guard"`
	AutoStart              *bool         `json:"auto_start" yaml:"auto_start"`
	PinExecutorAccount     *bool         `json:"pin_executor_account" yaml:"pin_executor_account"`
	RouteUnprefixedModels  *bool         `json:"route_unprefixed_models" yaml:"route_unprefixed_models"`
	SyncAuthFiles          *bool         `json:"sync_auth_files" yaml:"sync_auth_files"`
	ModelPrefix            string        `json:"model_prefix" yaml:"model_prefix"`
	AllowedMCPHosts        string        `json:"allowed_mcp_hosts" yaml:"allowed_mcp_hosts"`
	AllowedWebhookHosts    string        `json:"allowed_webhook_hosts" yaml:"allowed_webhook_hosts"`
	AllowedMediaHosts      string        `json:"allowed_media_hosts" yaml:"allowed_media_hosts"`
	Options                *PluginConfig `json:"options,omitempty" yaml:"options,omitempty"`
}

func ParsePluginConfig(raw []byte) (PluginConfig, config.Config, error) {
	var pcfg PluginConfig
	trimmed := strings.TrimSpace(string(raw))
	if trimmed != "" && trimmed != "null" && trimmed != "{}" {
		if err := yaml.Unmarshal(raw, &pcfg); err != nil {
			_ = json.Unmarshal(raw, &pcfg)
		}
		if pcfg.Options != nil {
			opt := *pcfg.Options
			if pcfg.DataDir == "" {
				pcfg.DataDir = opt.DataDir
			}
			if pcfg.AccountsDir == "" {
				pcfg.AccountsDir = opt.AccountsDir
			}
			if pcfg.Proxy == "" {
				pcfg.Proxy = opt.Proxy
			}
			if pcfg.WAABackend == "" {
				pcfg.WAABackend = opt.WAABackend
			}
			if pcfg.LoginBrowser == "" {
				pcfg.LoginBrowser = opt.LoginBrowser
			}
			if pcfg.CamoufoxPath == "" {
				pcfg.CamoufoxPath = opt.CamoufoxPath
			}
			if pcfg.WarmWorkers == nil {
				pcfg.WarmWorkers = opt.WarmWorkers
			}
			if pcfg.MaxActiveWorkers == nil {
				pcfg.MaxActiveWorkers = opt.MaxActiveWorkers
			}
			if pcfg.WarmStartupConc == nil {
				pcfg.WarmStartupConc = opt.WarmStartupConc
			}
			if pcfg.PerAccountConcurrency == nil {
				pcfg.PerAccountConcurrency = opt.PerAccountConcurrency
			}
			if len(pcfg.UpstreamChannels) == 0 {
				pcfg.UpstreamChannels = opt.UpstreamChannels
			}
			if pcfg.ModelPrefix == "" {
				pcfg.ModelPrefix = opt.ModelPrefix
			}
			if pcfg.RouteUnprefixedModels == nil {
				pcfg.RouteUnprefixedModels = opt.RouteUnprefixedModels
			}
			if pcfg.SyncAuthFiles == nil {
				pcfg.SyncAuthFiles = opt.SyncAuthFiles
			}
			if pcfg.ModelChannels == "" {
				pcfg.ModelChannels = opt.ModelChannels
			}
			if pcfg.RoutingStrategy == "" {
				pcfg.RoutingStrategy = opt.RoutingStrategy
			}
			if pcfg.AccountOrder == "" {
				pcfg.AccountOrder = opt.AccountOrder
			}
			if pcfg.MaxAccountSwitches == nil {
				pcfg.MaxAccountSwitches = opt.MaxAccountSwitches
			}
			if pcfg.AccountSwitchInterval == "" {
				pcfg.AccountSwitchInterval = opt.AccountSwitchInterval
			}
			if pcfg.MaxQuotaSwitches == "" {
				pcfg.MaxQuotaSwitches = opt.MaxQuotaSwitches
			}
			if pcfg.MaxHighDemandSwitches == "" {
				pcfg.MaxHighDemandSwitches = opt.MaxHighDemandSwitches
			}
			if pcfg.MaxRegenerations == nil {
				pcfg.MaxRegenerations = opt.MaxRegenerations
			}
			if pcfg.ModelAccounts == "" {
				pcfg.ModelAccounts = opt.ModelAccounts
			}
			if pcfg.ModelAliases == "" {
				pcfg.ModelAliases = opt.ModelAliases
			}
			if pcfg.ModelMapping == "" {
				pcfg.ModelMapping = opt.ModelMapping
			}
			if pcfg.ModelGroups == "" {
				pcfg.ModelGroups = opt.ModelGroups
			}
			if pcfg.BuildNativeNonstream == nil {
				pcfg.BuildNativeNonstream = opt.BuildNativeNonstream
			}
			if pcfg.NonstreamKeepalive == nil {
				pcfg.NonstreamKeepalive = opt.NonstreamKeepalive
			}
			if pcfg.FakeStream == nil {
				pcfg.FakeStream = opt.FakeStream
			}
			if pcfg.StripThoughtSignatures == nil {
				pcfg.StripThoughtSignatures = opt.StripThoughtSignatures
			}
			if pcfg.YouTubeLinks == nil {
				pcfg.YouTubeLinks = opt.YouTubeLinks
			}
			if pcfg.YouTubeLinksProcessing == "" {
				pcfg.YouTubeLinksProcessing = opt.YouTubeLinksProcessing
			}
			if pcfg.FileSharing == nil {
				pcfg.FileSharing = opt.FileSharing
			}
			if pcfg.FileSharingUploads == nil {
				pcfg.FileSharingUploads = opt.FileSharingUploads
			}
			if pcfg.FileSharingVideos == nil {
				pcfg.FileSharingVideos = opt.FileSharingVideos
			}
			if pcfg.FirstEventHedge == "" {
				pcfg.FirstEventHedge = opt.FirstEventHedge
			}
			if pcfg.FirstEventHedgeModels == "" {
				pcfg.FirstEventHedgeModels = opt.FirstEventHedgeModels
			}
			if pcfg.FirstEventTimeout == "" {
				pcfg.FirstEventTimeout = opt.FirstEventTimeout
			}
			if pcfg.SearchModelAliases == nil {
				pcfg.SearchModelAliases = opt.SearchModelAliases
			}
			if pcfg.DiscoverHiddenModels == nil {
				pcfg.DiscoverHiddenModels = opt.DiscoverHiddenModels
			}
			if pcfg.GoogleSearch == nil {
				pcfg.GoogleSearch = opt.GoogleSearch
			}
			if pcfg.EnableAssistantModels == nil {
				pcfg.EnableAssistantModels = opt.EnableAssistantModels
			}
			if pcfg.BuildChatModels == nil {
				pcfg.BuildChatModels = opt.BuildChatModels
			}
			if pcfg.HideModels == "" {
				pcfg.HideModels = opt.HideModels
			}
			if pcfg.GenerateContentAccounts == "" {
				pcfg.GenerateContentAccounts = opt.GenerateContentAccounts
			}
			if pcfg.BuildChatProtocol == "" {
				pcfg.BuildChatProtocol = opt.BuildChatProtocol
			}
			if pcfg.BuildChatAccounts == "" {
				pcfg.BuildChatAccounts = opt.BuildChatAccounts
			}
			if pcfg.ContinuationRewrite == nil {
				pcfg.ContinuationRewrite = opt.ContinuationRewrite
			}
			if pcfg.ContinuationPrompt == "" {
				pcfg.ContinuationPrompt = opt.ContinuationPrompt
			}
			if pcfg.OutputContinuationStep == nil {
				pcfg.OutputContinuationStep = opt.OutputContinuationStep
			}
			if pcfg.ReplyTool == nil {
				pcfg.ReplyTool = opt.ReplyTool
			}
			if pcfg.UserMessageRewrite == "" {
				pcfg.UserMessageRewrite = opt.UserMessageRewrite
			}
			if pcfg.ThinkingGuard == nil {
				pcfg.ThinkingGuard = opt.ThinkingGuard
			}
			if pcfg.AutoStart == nil {
				pcfg.AutoStart = opt.AutoStart
			}
			if pcfg.PinExecutorAccount == nil {
				pcfg.PinExecutorAccount = opt.PinExecutorAccount
			}
			if pcfg.AllowedMCPHosts == "" {
				pcfg.AllowedMCPHosts = opt.AllowedMCPHosts
			}
			if pcfg.AllowedWebhookHosts == "" {
				pcfg.AllowedWebhookHosts = opt.AllowedWebhookHosts
			}
			if pcfg.AllowedMediaHosts == "" {
				pcfg.AllowedMediaHosts = opt.AllowedMediaHosts
			}
		}
	}

	dataDir := strings.TrimSpace(pcfg.DataDir)
	if dataDir == "" {
		dataDir = strings.TrimSpace(os.Getenv("AISTUDIO2API_DATA_DIR"))
	}
	if dataDir == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			dataDir = filepath.Join(home, ".aistudio2api")
		} else {
			dataDir = filepath.Join(".", "data", "aistudio2api")
		}
	}
	dataDir = expandTildePath(dataDir)
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		legacyInAuthDir := filepath.Join(home, ".cli-proxy-api", "aistudio2api")
		if filepath.Clean(dataDir) == filepath.Clean(legacyInAuthDir) {
			dataDir = filepath.Join(home, ".aistudio2api")
		}
	}
	pcfg.DataDir = dataDir
	accountsDir := strings.TrimSpace(pcfg.AccountsDir)
	if accountsDir == "" {
		accountsDir = strings.TrimSpace(os.Getenv("AISTUDIO_AUTH_STATES"))
	}
	if accountsDir == "" {
		accountsDir = filepath.Join(dataDir, "accounts")
	}
	accountsDir = expandTildePath(accountsDir)
	_ = os.MkdirAll(accountsDir, 0o700)

	waaBackend := strings.ToLower(strings.TrimSpace(pcfg.WAABackend))
	if waaBackend == "" {
		waaBackend = strings.ToLower(strings.TrimSpace(os.Getenv("WAA_BACKEND")))
	}
	if waaBackend != config.WAABackendCamoufox && waaBackend != config.WAABackendSpiderMonkey {
		waaBackend = config.WAABackendSpiderMonkey
	}

	loginBrowser := strings.ToLower(strings.TrimSpace(pcfg.LoginBrowser))
	if loginBrowser == "" {
		loginBrowser = strings.ToLower(strings.TrimSpace(os.Getenv("LOGIN_BROWSER")))
	}
	switch loginBrowser {
	case config.LoginBrowserCamoufox, config.LoginBrowserChrome:
	default:
		loginBrowser = config.LoginBrowserAuto
	}
	pcfg.LoginBrowser = loginBrowser

	camoufoxPath := strings.TrimSpace(pcfg.CamoufoxPath)
	if camoufoxPath == "" {
		camoufoxPath = strings.TrimSpace(os.Getenv("CAMOUFOX_PATH"))
	}
	if camoufoxPath == "" {
		camoufoxPath = strings.TrimSpace(os.Getenv("AISTUDIO2API_CAMOUFOX_PATH"))
	}
	camoufoxPath = expandTildePath(camoufoxPath)
	pcfg.CamoufoxPath = camoufoxPath

	warmWorkers := 2
	if pcfg.WarmWorkers != nil && *pcfg.WarmWorkers >= 1 {
		warmWorkers = *pcfg.WarmWorkers
	}
	maxActive := 5
	if pcfg.MaxActiveWorkers != nil && *pcfg.MaxActiveWorkers >= 1 {
		maxActive = *pcfg.MaxActiveWorkers
	}
	if maxActive < warmWorkers {
		maxActive = warmWorkers
	}
	warmStartup := 2
	if pcfg.WarmStartupConc != nil && *pcfg.WarmStartupConc >= 1 {
		warmStartup = *pcfg.WarmStartupConc
	}
	perAccountConc := 2
	if pcfg.PerAccountConcurrency != nil && *pcfg.PerAccountConcurrency >= 1 {
		perAccountConc = *pcfg.PerAccountConcurrency
	}

	channels := pcfg.UpstreamChannels
	if len(channels) == 0 {
		channels = []string{"playground"}
	}

	hedge := strings.TrimSpace(pcfg.FirstEventHedge)
	if hedge == "" {
		hedge = config.FirstEventHedgeAuto
	}

	cfg := config.Default()
	cfg.AuthStates = accountsDir
	cfg.Proxy = strings.TrimSpace(pcfg.Proxy)
	cfg.WAABackend = waaBackend
	cfg.LoginBrowser = loginBrowser
	cfg.CamoufoxPath = camoufoxPath
	cfg.InitTimeout = 2 * time.Minute
	cfg.RequestTimeout = 10 * time.Minute
	cfg.WarmWorkerLimit = warmWorkers
	cfg.MaxActiveWorkers = maxActive
	cfg.WarmStartupConcurrency = warmStartup
	cfg.PerAccountConcurrency = perAccountConc
	cfg.UpstreamChannels = channels
	cfg.ModelChannels = strings.TrimSpace(pcfg.ModelChannels)
	if strategy := strings.TrimSpace(pcfg.RoutingStrategy); strategy == "round-robin" || strategy == "fill-first" {
		cfg.RoutingStrategy = strategy
	}
	cfg.AccountOrder = strings.TrimSpace(pcfg.AccountOrder)
	if pcfg.MaxAccountSwitches != nil && *pcfg.MaxAccountSwitches >= 0 {
		cfg.MaxAccountSwitches = *pcfg.MaxAccountSwitches
	}
	switchInterval := strings.ToLower(strings.TrimSpace(pcfg.AccountSwitchInterval))
	if switchInterval == "" {
		switchInterval = strings.ToLower(strings.TrimSpace(os.Getenv("ACCOUNT_SWITCH_INTERVAL")))
	}
	if switchInterval == "" {
		switchInterval = config.AccountSwitchIntervalOff
	}
	if _, err := config.ParseAccountSwitchInterval(switchInterval); err == nil {
		cfg.AccountSwitchInterval = switchInterval
	}
	maxQuotaSwitches := strings.ToLower(strings.TrimSpace(pcfg.MaxQuotaSwitches))
	if maxQuotaSwitches == "" {
		maxQuotaSwitches = strings.ToLower(strings.TrimSpace(os.Getenv("MAX_QUOTA_SWITCHES")))
	}
	if maxQuotaSwitches == "" {
		maxQuotaSwitches = config.MaxQuotaSwitchesOff
	}
	if _, _, err := config.ParseMaxQuotaSwitches(maxQuotaSwitches); err == nil {
		cfg.MaxQuotaSwitches = maxQuotaSwitches
	}
	maxHighDemandSwitches := strings.ToLower(strings.TrimSpace(pcfg.MaxHighDemandSwitches))
	if maxHighDemandSwitches == "" {
		maxHighDemandSwitches = strings.ToLower(strings.TrimSpace(os.Getenv("MAX_HIGH_DEMAND_SWITCHES")))
	}
	if maxHighDemandSwitches == "" {
		maxHighDemandSwitches = config.MaxHighDemandSwitchesShared
	}
	if _, _, err := config.ParseMaxHighDemandSwitches(maxHighDemandSwitches); err == nil {
		cfg.MaxHighDemandSwitches = maxHighDemandSwitches
	}
	if pcfg.MaxRegenerations != nil && *pcfg.MaxRegenerations >= 0 {
		cfg.MaxRegenerations = *pcfg.MaxRegenerations
	}
	cfg.ModelAccounts = strings.TrimSpace(pcfg.ModelAccounts)
	aliasesRaw := strings.TrimSpace(pcfg.ModelAliases)
	if aliasesRaw == "" {
		aliasesRaw = strings.TrimSpace(pcfg.ModelMapping)
	}
	cfg.ModelMapping = normalizeModelAliasesString(aliasesRaw)
	modelGroupsRaw := strings.TrimSpace(pcfg.ModelGroups)
	if modelGroupsRaw == "" {
		modelGroupsRaw = strings.TrimSpace(os.Getenv("MODEL_GROUPS"))
	}
	if _, err := config.ParseModelGroups(modelGroupsRaw); err == nil {
		cfg.ModelGroups = modelGroupsRaw
	}
	cfg.BuildNativeNonstream = boolOrDefault(pcfg.BuildNativeNonstream, true)
	cfg.NonstreamKeepalive = boolOrDefault(pcfg.NonstreamKeepalive, false)
	cfg.FakeStream = boolOrDefault(pcfg.FakeStream, false)
	cfg.StripThoughtSignatures = boolOrDefault(pcfg.StripThoughtSignatures, false)
	cfg.YouTubeLinks = boolOrDefault(pcfg.YouTubeLinks, true)
	ytProcessing := strings.ToLower(strings.TrimSpace(pcfg.YouTubeLinksProcessing))
	if ytProcessing == "" {
		ytProcessing = strings.ToLower(strings.TrimSpace(os.Getenv("YOUTUBE_LINKS_PROCESSING")))
	}
	if ytProcessing == config.YouTubeLinksProcessingDefault || ytProcessing == config.YouTubeLinksProcessingAgentic {
		cfg.YouTubeLinksProcessing = ytProcessing
	}
	cfg.FileSharing = boolOrDefault(pcfg.FileSharing, false)
	cfg.FileSharingUploads = boolOrDefault(pcfg.FileSharingUploads, true)
	cfg.FileSharingVideos = boolOrDefault(pcfg.FileSharingVideos, true)
	hedgeModels := strings.TrimSpace(pcfg.FirstEventHedgeModels)
	if hedgeModels == "" {
		hedgeModels = strings.TrimSpace(os.Getenv("FIRST_EVENT_HEDGE_MODELS"))
	}
	cfg.FirstEventHedge = hedge
	cfg.FirstEventHedgeModels = hedgeModels
	firstEventTimeout := strings.ToLower(strings.TrimSpace(pcfg.FirstEventTimeout))
	if firstEventTimeout == "" {
		firstEventTimeout = strings.ToLower(strings.TrimSpace(os.Getenv("FIRST_EVENT_TIMEOUT")))
	}
	if firstEventTimeout == "" {
		// 默认启用 45 秒首事件超时保护（自动豁免 Deep Research 等后台/Agent 模型），
		// 避免上游偶发静默挂起（如 googleSearch 120s 无响应）长期卡死客户端，超时后自动切换其他可用账号重试。
		firstEventTimeout = "45"
	}
	if _, err := config.ParseFirstEventTimeout(firstEventTimeout); err == nil {
		cfg.FirstEventTimeout = firstEventTimeout
	}
	cfg.SearchModelAliases = boolOrDefault(pcfg.SearchModelAliases, true)
	cfg.DiscoverHiddenModels = boolOrDefault(pcfg.DiscoverHiddenModels, false)
	cfg.GoogleSearch = boolOrDefault(pcfg.GoogleSearch, false)
	enableAssistant := false
	switch {
	case pcfg.EnableAssistantModels != nil && pcfg.BuildChatModels != nil:
		enableAssistant = *pcfg.EnableAssistantModels && *pcfg.BuildChatModels
	case pcfg.EnableAssistantModels != nil:
		enableAssistant = *pcfg.EnableAssistantModels
	case pcfg.BuildChatModels != nil:
		enableAssistant = *pcfg.BuildChatModels
	}
	cfg.EnableAssistantModels = enableAssistant
	cfg.BuildChatModels = enableAssistant
	hideModels := strings.TrimSpace(pcfg.HideModels)
	if hideModels == "" {
		hideModels = strings.TrimSpace(os.Getenv("HIDE_MODELS"))
	}
	cfg.HideModels = hideModels
	generateContentAccounts := strings.TrimSpace(pcfg.GenerateContentAccounts)
	if generateContentAccounts == "" {
		generateContentAccounts = strings.TrimSpace(os.Getenv("GENERATE_CONTENT_ACCOUNTS"))
	}
	cfg.GenerateContentAccounts = generateContentAccounts
	buildChatProtocol := strings.ToLower(strings.TrimSpace(pcfg.BuildChatProtocol))
	if buildChatProtocol == "" {
		buildChatProtocol = strings.ToLower(strings.TrimSpace(os.Getenv("BUILD_CHAT_PROTOCOL")))
	}
	switch buildChatProtocol {
	case config.BuildChatProtocolAgency, config.BuildChatProtocolLegacy:
		cfg.BuildChatProtocol = buildChatProtocol
	default:
		cfg.BuildChatProtocol = config.BuildChatProtocolAuto
	}
	buildChatAccounts := strings.TrimSpace(pcfg.BuildChatAccounts)
	if buildChatAccounts == "" {
		buildChatAccounts = strings.TrimSpace(os.Getenv("BUILD_CHAT_ACCOUNTS"))
	}
	cfg.BuildChatAccounts = buildChatAccounts
	cfg.ContinuationRewrite = boolOrDefault(pcfg.ContinuationRewrite, true)
	if strings.TrimSpace(pcfg.ContinuationPrompt) != "" {
		cfg.ContinuationPrompt = strings.TrimSpace(pcfg.ContinuationPrompt)
	}
	if pcfg.OutputContinuationStep != nil && *pcfg.OutputContinuationStep >= 1 && *pcfg.OutputContinuationStep <= config.MaxOutputContinuationStep {
		cfg.OutputContinuationStep = *pcfg.OutputContinuationStep
	}
	cfg.ReplyTool = boolOrDefault(pcfg.ReplyTool, false)
	userMessageRewrite := strings.ToLower(strings.TrimSpace(pcfg.UserMessageRewrite))
	if userMessageRewrite == "" {
		userMessageRewrite = strings.ToLower(strings.TrimSpace(os.Getenv("USER_MESSAGE_REWRITE")))
	}
	switch userMessageRewrite {
	case config.UserMessageRewriteTraditional, config.UserMessageRewriteMartian:
		cfg.UserMessageRewrite = userMessageRewrite
	default:
		cfg.UserMessageRewrite = config.UserMessageRewriteOff
	}
	cfg.ThinkingGuard = boolOrDefault(pcfg.ThinkingGuard, false)
	cfg.AutoStart = boolOrDefault(pcfg.AutoStart, true)
	cfg.MediaOutput = config.MediaOutputInline
	cfg.AllowedMCPHosts = strings.TrimSpace(pcfg.AllowedMCPHosts)
	cfg.AllowedWebhookHosts = strings.TrimSpace(pcfg.AllowedWebhookHosts)
	cfg.AllowedMediaHosts = strings.TrimSpace(pcfg.AllowedMediaHosts)

	pcfg.ModelPrefix = strings.TrimSpace(pcfg.ModelPrefix)
	return pcfg, cfg, nil
}

func boolOrDefault(ptr *bool, def bool) bool {
	if ptr == nil {
		return def
	}
	return *ptr
}

func normalizeModelAliasesString(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !strings.Contains(part, ":") && strings.Contains(part, "=") {
			part = strings.Replace(part, "=", ":", 1)
		}
		out = append(out, part)
	}
	return strings.Join(out, ",")
}
