package cpa

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/app"
	"github.com/Mag1cFall/AIStudio2API/internal/pluginapi"
)

type rpcManagementRequest struct {
	pluginapi.ManagementRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type rpcManagementRegistrationResponse struct {
	Routes    []pluginapi.ManagementRoute `json:"routes,omitempty"`
	Resources []pluginapi.ResourceRoute   `json:"resources,omitempty"`
}

func (p *Plugin) handleCLIRegister() (any, error) {
	return pluginapi.CommandLineRegistrationResponse{
		Flags: []pluginapi.CommandLineFlag{
			{
				Name:         "aistudio2api-login",
				Type:         "bool",
				DefaultValue: "false",
				Usage:        "Launch local isolated browser (Camoufox if installed, else Chrome) to sign in to Google AI Studio and import account",
			},
			{
				Name:         "aistudio2api-status",
				Type:         "bool",
				DefaultValue: "false",
				Usage:        "Print AIStudio2API plugin account pool and SpiderMonkey runtime status",
			},
		},
	}, nil
}

func (p *Plugin) handleCLIRun(raw []byte) (any, error) {
	var req pluginapi.CommandLineExecutionRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	rt, err := p.Runtime()
	if err != nil {
		return pluginapi.CommandLineExecutionResponse{
			ExitCode: 1,
			Stderr:   []byte("Failed to initialize AIStudio2API runtime: " + err.Error() + "\n"),
		}, nil
	}

	if flag, ok := req.TriggeredFlags["aistudio2api-login"]; ok && flag.Set && strings.EqualFold(flag.Value, "true") {
		if !p.chromeLogin.TryLock() {
			return pluginapi.CommandLineExecutionResponse{
				ExitCode: 1,
				Stderr:   []byte("Another isolated browser login or verification window is already in progress.\n"),
			}, nil
		}
		defer p.chromeLogin.Unlock()
		created, err := rt.Admin.CreateAccount(p.pluginCtx(), api.AccountCreateInput{
			Proxy: p.appConfigSnapshot().Proxy,
		}, nil)
		if err != nil {
			return pluginapi.CommandLineExecutionResponse{
				ExitCode: 1,
				Stderr:   []byte("Isolated browser login failed: " + err.Error() + "\n"),
			}, nil
		}
		_ = p.SyncAccountToHostAuth("", created)
		out, _ := json.MarshalIndent(redactAdminAccount(created), "", "  ")
		return pluginapi.CommandLineExecutionResponse{
			ExitCode: 0,
			Stdout:   []byte("Successfully logged in and imported AI Studio account:\n" + string(out) + "\n"),
		}, nil
	}

	if flag, ok := req.TriggeredFlags["aistudio2api-status"]; ok && flag.Set && strings.EqualFold(flag.Value, "true") {
		ctx := p.pluginCtx()
		status, _ := rt.Admin.Status(ctx)
		accounts, _ := rt.Admin.Accounts(ctx)
		out, _ := json.MarshalIndent(map[string]any{
			"status":   status,
			"accounts": redactAdminAccounts(accounts),
		}, "", "  ")
		return pluginapi.CommandLineExecutionResponse{
			ExitCode: 0,
			Stdout:   []byte(string(out) + "\n"),
		}, nil
	}

	return pluginapi.CommandLineExecutionResponse{ExitCode: 0}, nil
}

func (p *Plugin) setResourceBasePath(rawPath string) {
	cleaned := strings.TrimRight(strings.TrimSpace(rawPath), "/")
	if cleaned == "" || !strings.HasPrefix(cleaned, "/") {
		return
	}
	p.excludedMu.Lock()
	p.resourceBasePath = cleaned
	p.excludedMu.Unlock()
}

func (p *Plugin) resourceBasePathOrDefault() string {
	p.excludedMu.RLock()
	base := p.resourceBasePath
	p.excludedMu.RUnlock()
	if base != "" {
		return base
	}
	return "/v0/resource/plugins/" + PluginID
}

func (p *Plugin) isResourceRequestPath(path string) bool {
	if path == "/accounts" || path == "/" {
		return true
	}
	for _, prefix := range []string{
		"/v0/resource/plugins/" + PluginID,
		"/v8/resource/plugins/" + PluginID,
		p.resourceBasePathOrDefault(),
	} {
		if prefix != "" && (path == prefix || strings.HasPrefix(path, prefix+"/")) {
			return true
		}
	}
	return false
}

// normalizePluginManagementPath strips any host management prefix (/v8/management/plugin-routes/<id>,
// /v8/management, or /v0/management) so handlers dispatch uniformly on canonical /aistudio2api/... paths.
func normalizePluginManagementPath(path string) string {
	cleaned := strings.TrimRight(strings.TrimSpace(path), "/")
	if cleaned == "" {
		return "/"
	}
	for _, prefix := range []string{
		"/v8/management/plugin-routes/" + PluginID,
		"/v8/management",
		"/v0/management",
	} {
		if strings.HasPrefix(cleaned, prefix+"/") {
			return strings.TrimPrefix(cleaned, prefix)
		}
	}
	return cleaned
}

func (p *Plugin) handleManagementRegister(raw []byte) (any, error) {
	if len(raw) > 0 {
		var regReq struct {
			BasePath              string `json:"BasePath"`
			BasePathSnake         string `json:"base_path"`
			ResourceBasePath      string `json:"ResourceBasePath"`
			ResourceBasePathSnake string `json:"resource_base_path"`
		}
		if json.Unmarshal(raw, &regReq) == nil {
			resBase := strings.TrimSpace(regReq.ResourceBasePath)
			if resBase == "" {
				resBase = strings.TrimSpace(regReq.ResourceBasePathSnake)
			}
			if resBase != "" {
				p.setResourceBasePath(resBase)
			}
		}
	}
	return rpcManagementRegistrationResponse{
		Routes: []pluginapi.ManagementRoute{
			{Method: http.MethodGet, Path: "/aistudio2api/status", Description: "Get AIStudio2API runtime status, accounts, models, and cooldowns"},
			{Method: http.MethodPost, Path: "/aistudio2api/service/start", Description: "Start AIStudio2API generation service and SpiderMonkey WAA workers"},
			{Method: http.MethodPost, Path: "/aistudio2api/service/stop", Description: "Stop AIStudio2API generation service"},
			{Method: http.MethodGet, Path: "/aistudio2api/accounts", Description: "List AIStudio2API accounts"},
			{Method: http.MethodPost, Path: "/aistudio2api/accounts", Description: "Import AIStudio2API account from Cookie header or StorageState JSON"},
			{Method: http.MethodPost, Path: "/aistudio2api/accounts/login-browser", Description: "Launch local isolated browser (Camoufox if installed, else Chrome) to sign in to Google AI Studio and auto-import account"},
			{Method: http.MethodPost, Path: "/aistudio2api/accounts/relogin", Description: "Re-authenticate an existing AIStudio2API account via local isolated browser (Camoufox if installed, else Chrome)"},
			{Method: http.MethodPost, Path: "/aistudio2api/accounts/verify", Description: "Open AI Studio verify-account page in isolated browser reusing the account's persisted fingerprint, proxy, and cookies"},
			{Method: http.MethodPost, Path: "/aistudio2api/accounts/discover-cookies", Description: "Discover Google accounts inside pasted Cookie text"},
			{Method: http.MethodPost, Path: "/aistudio2api/accounts/refresh", Description: "Refresh an account's model catalog and benefit tier"},
			{Method: http.MethodPost, Path: "/aistudio2api/accounts/update", Description: "Update account settings (enabled, proxy, locale, timezone)"},
			{Method: http.MethodPost, Path: "/aistudio2api/accounts/state", Description: "Set an account state to ready or disabled"},
			{Method: http.MethodPost, Path: "/aistudio2api/accounts/delete", Description: "Delete an account"},
			{Method: http.MethodGet, Path: "/aistudio2api/accounts/exits", Description: "Inspect egress IP, country, timezone, and locale per configured proxy"},
			{Method: http.MethodPost, Path: "/aistudio2api/accounts/sync-auth", Description: "Sync all AIStudio2API accounts to CLIProxyAPI auths/ directory"},
			{Method: http.MethodPost, Path: "/aistudio2api/cooldowns/clear", Description: "Clear account cooldowns"},
			{Method: http.MethodGet, Path: "/aistudio2api/models", Description: "List discovered AI Studio models"},
			{Method: http.MethodGet, Path: "/aistudio2api/logs", Description: "List recent AIStudio2API logs"},
		},
		Resources: []pluginapi.ResourceRoute{
			{
				Path:        "/accounts",
				Menu:        "AI Studio (WAA)",
				Description: "AI Studio 账户、SpiderMonkey WAA 与冷却管理",
			},
		},
	}, nil
}

func (p *Plugin) handleManagementHandle(raw []byte) (any, error) {
	var req rpcManagementRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}

	rawPath := strings.TrimSpace(req.Path)
	path := rawPath
	var rawQuery url.Values
	if idx := strings.IndexByte(rawPath, '?'); idx >= 0 {
		rawQuery, _ = url.ParseQuery(rawPath[idx+1:])
		path = rawPath[:idx]
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}

	// Serve static Web Resource UI only (strictly passive HTML/CSS/JS per CPA Route Boundary policy)
	if p.isResourceRequestPath(path) {
		return pluginapi.ManagementResponse{
			StatusCode: http.StatusOK,
			Headers: http.Header{
				"Content-Type":  []string{"text/html; charset=utf-8"},
				"Cache-Control": []string{"no-store"},
			},
			Body: []byte(webUIDashboardHTML),
		}, nil
	}
	path = normalizePluginManagementPath(path)
	rt, err := p.Runtime()
	if err != nil {
		return jsonManagementResponse(http.StatusInternalServerError, map[string]any{
			"error": err.Error(),
		}), nil
	}

	ctx := p.pluginCtx()
	switch {
	case method == http.MethodGet && path == "/aistudio2api/status":
		return p.buildStatusManagementResponse(rt), nil
	case method == http.MethodPost && path == "/aistudio2api/service/start":
		status, err := rt.Admin.StartService(ctx)
		if err != nil {
			return jsonManagementResponse(http.StatusBadGateway, map[string]any{"error": err.Error(), "status": status}), nil
		}
		p.serviceStopped.Store(false)
		if boolOrDefault(p.Config().SyncAuthFiles, true) {
			p.setHostAuthFilesDisabled(rt, false)
		}
		return jsonManagementResponse(http.StatusOK, map[string]any{"status": status}), nil

	case method == http.MethodPost && path == "/aistudio2api/service/stop":
		p.serviceStopped.Store(true)
		status, err := rt.Admin.StopService(ctx)
		if err != nil {
			return jsonManagementResponse(http.StatusBadGateway, map[string]any{"error": err.Error(), "status": status}), nil
		}
		if boolOrDefault(p.Config().SyncAuthFiles, true) {
			p.setHostAuthFilesDisabled(rt, true)
		}
		return jsonManagementResponse(http.StatusOK, map[string]any{"status": status}), nil
	case method == http.MethodGet && path == "/aistudio2api/accounts":
		accounts, err := rt.Admin.Accounts(ctx)
		if err != nil {
			return jsonManagementResponse(http.StatusInternalServerError, map[string]any{"error": err.Error()}), nil
		}
		return jsonManagementResponse(http.StatusOK, map[string]any{"accounts": redactAdminAccounts(accounts)}), nil
	case method == http.MethodGet && path == "/aistudio2api/accounts/exits":
		exits, err := rt.Admin.AccountExits(ctx)
		if err != nil {
			return jsonManagementResponse(http.StatusBadGateway, map[string]any{"error": err.Error()}), nil
		}
		for i := range exits {
			exits[i].Proxy = redactProxyURLString(exits[i].Proxy)
		}
		return jsonManagementResponse(http.StatusOK, map[string]any{"exits": exits}), nil

	case method == http.MethodPost && path == "/aistudio2api/accounts/login-browser":
		if !p.chromeLogin.TryLock() {
			return jsonManagementResponse(http.StatusConflict, map[string]any{"error": "已有一个本机隔离登录窗口正在进行中，请在该窗口完成登录或关闭它后重试"}), nil
		}
		defer p.chromeLogin.Unlock()
		var input api.AccountCreateInput
		if len(req.Body) > 0 {
			_ = json.Unmarshal(req.Body, &input)
		}
		created, err := rt.Admin.CreateAccount(ctx, input, nil)
		if err != nil {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		if created.Enabled {
			p.serviceStopped.Store(false)
		}
		_ = p.SyncAccountToHostAuth(req.HostCallbackID, created)
		p.startRuntimeAsync(rt)
		return jsonManagementResponse(http.StatusCreated, map[string]any{"account": redactAdminAccount(created)}), nil
	case method == http.MethodPost && path == "/aistudio2api/accounts/relogin":
		if !p.chromeLogin.TryLock() {
			return jsonManagementResponse(http.StatusConflict, map[string]any{"error": "已有一个本机隔离登录窗口正在进行中，请在该窗口完成登录或关闭它后重试"}), nil
		}
		defer p.chromeLogin.Unlock()
		var body struct {
			AccountID string  `json:"account_id"`
			Proxy     *string `json:"proxy,omitempty"`
		}
		if len(req.Body) > 0 {
			_ = json.Unmarshal(req.Body, &body)
		}
		accountID := strings.TrimSpace(body.AccountID)
		var updated api.AdminAccount
		var err error
		if accountID != "" {
			if body.Proxy != nil {
				if existing, eErr := rt.Admin.Accounts(ctx); eErr == nil {
					for _, acc := range existing {
						if strings.EqualFold(acc.ID, accountID) {
							if resolvedProxy, changed := resolveUpdatedProxy(body.Proxy, acc.Proxy); changed {
								locale := acc.Locale
								if locale == "" {
									locale = "en-US"
								}
								tz := acc.Timezone
								if tz == "" {
									tz = "America/Los_Angeles"
								}
								_, _ = rt.Admin.UpdateAccount(ctx, accountID, api.AccountInput{
									Label:    accountID,
									Note:     acc.Note,
									Enabled:  acc.Enabled,
									Proxy:    resolvedProxy,
									Locale:   locale,
									Timezone: tz,
								})
							}
							break
						}
					}
				}
			}
			updated, err = rt.Admin.LoginAccount(ctx, accountID, nil)
		} else {
			proxyVal := ""
			if body.Proxy != nil {
				proxyVal = strings.TrimSpace(*body.Proxy)
			}
			updated, err = rt.Admin.CreateAccount(ctx, api.AccountCreateInput{Proxy: proxyVal}, nil)
		}
		if err != nil {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		if updated.Enabled {
			p.serviceStopped.Store(false)
		}
		_ = p.SyncAccountToHostAuth(req.HostCallbackID, updated)
		p.startRuntimeAsync(rt)
		return jsonManagementResponse(http.StatusOK, map[string]any{"account": redactAdminAccount(updated)}), nil
	case method == http.MethodPost && path == "/aistudio2api/accounts/verify":
		if !p.chromeLogin.TryLock() {
			return jsonManagementResponse(http.StatusConflict, map[string]any{"error": "已有一个本机隔离登录或验证窗口正在进行中，请在该窗口完成后重试"}), nil
		}
		defer p.chromeLogin.Unlock()
		var body struct {
			AccountID string `json:"account_id"`
		}
		if len(req.Body) > 0 {
			_ = json.Unmarshal(req.Body, &body)
		}
		accountID := strings.TrimSpace(body.AccountID)
		if accountID == "" {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": "account_id is required"}), nil
		}
		verified, err := rt.Admin.VerifyAccount(ctx, accountID, nil)
		if err != nil {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		if verified.Enabled {
			p.serviceStopped.Store(false)
		}
		_ = p.SyncAccountToHostAuth(req.HostCallbackID, verified)
		p.startRuntimeAsync(rt)
		return jsonManagementResponse(http.StatusOK, map[string]any{
			"account":               redactAdminAccount(verified),
			"verification_required": verified.VerificationRequired,
		}), nil
	case method == http.MethodPost && path == "/aistudio2api/accounts/discover-cookies":
		var input api.CookieImportInput
		if err := json.Unmarshal(req.Body, &input); err != nil {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		discovered, err := rt.Admin.DiscoverCookieAccounts(ctx, input)
		if err != nil {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		return jsonManagementResponse(http.StatusOK, map[string]any{"accounts": discovered}), nil

	case method == http.MethodPost && path == "/aistudio2api/accounts":
		var body struct {
			Label        string                 `json:"label"`
			Email        string                 `json:"email"`
			AuthUser     int                    `json:"auth_user"`
			Proxy        string                 `json:"proxy"`
			Locale       string                 `json:"locale"`
			Timezone     string                 `json:"timezone"`
			Cookies      string                 `json:"cookies"`
			StorageState *aistudio.StorageState `json:"storage_state"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": "invalid JSON body: " + err.Error()}), nil
		}
		var state aistudio.StorageState
		if body.StorageState != nil && len(body.StorageState.Cookies) > 0 {
			state = *body.StorageState
		} else if strings.TrimSpace(body.Cookies) != "" {
			parsed, err := aistudio.ParseCookieText(body.Cookies)
			if err != nil {
				return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": "failed to parse cookies: " + err.Error()}), nil
			}
			state = parsed
		} else {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": "cookies or storage_state is required"}), nil
		}

		label := strings.TrimSpace(body.Label)
		if label == "" {
			label = strings.TrimSpace(body.Email)
		}
		created, err := rt.Admin.ImportAccountState(ctx, api.AccountStateInput{
			Label:        label,
			AuthUser:     body.AuthUser,
			Proxy:        body.Proxy,
			Locale:       body.Locale,
			Timezone:     body.Timezone,
			StorageState: state,
		})
		if err != nil {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		if created.Enabled {
			p.serviceStopped.Store(false)
		}
		_ = p.SyncAccountToHostAuth(req.HostCallbackID, created)
		p.startRuntimeAsync(rt)
		return jsonManagementResponse(http.StatusCreated, map[string]any{"account": redactAdminAccount(created)}), nil

	case method == http.MethodPost && path == "/aistudio2api/accounts/refresh":
		var body struct {
			AccountID string `json:"account_id"`
		}
		_ = json.Unmarshal(req.Body, &body)
		if strings.TrimSpace(body.AccountID) == "" {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": "account_id is required"}), nil
		}
		models, err := rt.RefreshAccountModels(ctx, body.AccountID)
		if err != nil {
			return jsonManagementResponse(http.StatusBadGateway, map[string]any{"error": err.Error()}), nil
		}
		if accounts, err := rt.Admin.Accounts(ctx); err == nil {
			for _, acc := range accounts {
				if strings.EqualFold(acc.ID, body.AccountID) {
					_ = p.SyncAccountToHostAuth(req.HostCallbackID, acc)
				}
			}
		}
		return jsonManagementResponse(http.StatusOK, map[string]any{"models_count": len(models), "models": models}), nil

	case method == http.MethodPost && path == "/aistudio2api/accounts/update":
		var body struct {
			AccountID string  `json:"account_id"`
			Note      *string `json:"note,omitempty"`
			Enabled   *bool   `json:"enabled,omitempty"`
			Proxy     *string `json:"proxy,omitempty"`
			Locale    string  `json:"locale"`
			Timezone  string  `json:"timezone"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		locale := strings.TrimSpace(body.Locale)
		timezone := strings.TrimSpace(body.Timezone)
		existingProxy := ""
		existingNote := ""
		existingEnabled := true
		if existing, err := rt.Admin.Accounts(ctx); err == nil {
			for _, acc := range existing {
				if strings.EqualFold(acc.ID, body.AccountID) {
					existingProxy = acc.Proxy
					existingNote = acc.Note
					existingEnabled = acc.Enabled
					if locale == "" {
						locale = acc.Locale
					}
					if timezone == "" {
						timezone = acc.Timezone
					}
					break
				}
			}
		}
		if locale == "" {
			locale = "en-US"
		}
		if timezone == "" {
			timezone = "America/Los_Angeles"
		}
		note := existingNote
		if body.Note != nil {
			note = strings.TrimSpace(*body.Note)
		}
		enabled := existingEnabled
		if body.Enabled != nil {
			enabled = *body.Enabled
		}
		resolvedProxy, _ := resolveUpdatedProxy(body.Proxy, existingProxy)
		updated, err := rt.Admin.UpdateAccount(ctx, body.AccountID, api.AccountInput{
			Label:    body.AccountID,
			Note:     note,
			Enabled:  enabled,
			Proxy:    resolvedProxy,
			Locale:   locale,
			Timezone: timezone,
		})
		if err != nil {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		_ = p.SyncAccountToHostAuth(req.HostCallbackID, updated)
		return jsonManagementResponse(http.StatusOK, map[string]any{"account": redactAdminAccount(updated)}), nil

	case method == http.MethodPost && path == "/aistudio2api/accounts/state":
		var body struct {
			AccountID string `json:"account_id"`
			State     string `json:"state"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		accountID := strings.TrimSpace(body.AccountID)
		targetState := strings.ToLower(strings.TrimSpace(body.State))
		if accountID == "" {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": "account_id is required"}), nil
		}
		updated, err := rt.Admin.SetAccountState(ctx, accountID, targetState)
		if err != nil {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		if targetState == string(aistudio.AccountReady) {
			p.unhealthySyncMu.Lock()
			delete(p.unhealthySynced, strings.ToLower(accountID))
			p.unhealthySyncMu.Unlock()
		}
		_ = p.SyncAccountToHostAuth(req.HostCallbackID, updated)
		if updated.Enabled && !p.serviceStopped.Load() {
			p.startRuntimeAsync(rt)
		}
		return jsonManagementResponse(http.StatusOK, map[string]any{"account": redactAdminAccount(updated)}), nil
	case method == http.MethodPost && path == "/aistudio2api/accounts/delete":
		var body struct {
			AccountID string `json:"account_id"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		if err := rt.Admin.DeleteAccount(ctx, body.AccountID); err != nil {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		p.RemoveAccountFromHostAuth(body.AccountID)
		return jsonManagementResponse(http.StatusOK, map[string]any{"deleted": body.AccountID}), nil

	case method == http.MethodPost && path == "/aistudio2api/accounts/sync-auth":
		accounts, err := rt.Admin.Accounts(ctx)
		if err != nil {
			return jsonManagementResponse(http.StatusInternalServerError, map[string]any{"error": err.Error()}), nil
		}
		synced := 0
		var syncErrors []string
		for _, acc := range accounts {
			if err := p.SyncAccountToHostAuth(req.HostCallbackID, acc); err != nil {
				syncErrors = append(syncErrors, fmt.Sprintf("%s: %v", acc.ID, err))
			} else {
				synced++
			}
		}
		return jsonManagementResponse(http.StatusOK, map[string]any{
			"synced": synced,
			"errors": syncErrors,
		}), nil

	case method == http.MethodPost && path == "/aistudio2api/cooldowns/clear":
		var body struct {
			AccountID string `json:"account_id"`
			Scope     string `json:"scope"`
		}
		_ = json.Unmarshal(req.Body, &body)
		accountID := strings.TrimSpace(body.AccountID)
		scope := strings.TrimSpace(body.Scope)
		if accountID == "" {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": "请指定要清除冷却的账户邮箱 (account_id)"}), nil
		}
		if err := rt.Admin.ClearCooldown(ctx, accountID, scope); err != nil {
			return jsonManagementResponse(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		return jsonManagementResponse(http.StatusOK, map[string]any{"cleared": true, "account_id": accountID}), nil
	case method == http.MethodGet && path == "/aistudio2api/models":
		models, err := rt.Admin.CatalogModels(ctx)
		if err != nil || len(models) == 0 {
			models = p.collectRawCatalogModels("")
		}
		return jsonManagementResponse(http.StatusOK, map[string]any{"models": models}), nil

	case method == http.MethodGet && path == "/aistudio2api/logs":
		limit := 0
		if vals := req.Query["limit"]; len(vals) > 0 {
			limit, _ = strconv.Atoi(strings.TrimSpace(vals[0]))
		} else if rawQuery != nil {
			limit, _ = strconv.Atoi(strings.TrimSpace(rawQuery.Get("limit")))
		}
		if limit > 2000 {
			limit = 2000
		}
		logs := rt.RecentLogsLimited(limit)
		return jsonManagementResponse(http.StatusOK, map[string]any{"logs": logs}), nil
	default:
		return jsonManagementResponse(http.StatusNotFound, map[string]any{
			"error": fmt.Sprintf("route %s %s not found", method, path),
		}), nil
	}
}

func redactProxyURLString(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.User == nil {
		return trimmed
	}
	return parsed.Redacted()
}

func redactAdminAccount(acc api.AdminAccount) api.AdminAccount {
	acc.Proxy = redactProxyURLString(acc.Proxy)
	acc.Egress = redactProxyURLString(acc.Egress)
	return acc
}

func redactAdminAccounts(accounts []api.AdminAccount) []api.AdminAccount {
	out := make([]api.AdminAccount, len(accounts))
	for i := range accounts {
		out[i] = redactAdminAccount(accounts[i])
	}
	return out
}

func resolveUpdatedProxy(newProxyPtr *string, existingProxy string) (string, bool) {
	cur := strings.TrimSpace(existingProxy)
	if newProxyPtr == nil {
		return cur, false
	}
	candidate := strings.TrimSpace(*newProxyPtr)
	if candidate == "" {
		return "", cur != ""
	}
	if cur != "" && candidate == redactProxyURLString(cur) {
		return cur, false
	}
	// 用户在 WebUI 中仅修改带密码代理的端口/主机时，输入框中的密码为 url.Redacted() 产生的 "xxxxx"；
	// 当新旧 URL 用户名相同且旧 URL 存在真实密码时自动回填原密码，避免字面 "xxxxx" 覆盖凭据。
	if cur != "" {
		if curURL, curErr := url.Parse(cur); curErr == nil && curURL.User != nil {
			if oldPass, hasOldPass := curURL.User.Password(); hasOldPass {
				if candURL, candErr := url.Parse(candidate); candErr == nil && candURL.User != nil {
					if candPass, hasCandPass := candURL.User.Password(); hasCandPass && candPass == "xxxxx" && candURL.User.Username() == curURL.User.Username() {
						candURL.User = url.UserPassword(candURL.User.Username(), oldPass)
						candidate = candURL.String()
					}
				}
			}
		}
	}
	return candidate, candidate != cur
}

func (p *Plugin) buildStatusManagementResponse(rt *app.PluginRuntime) pluginapi.ManagementResponse {
	ctx := p.pluginCtx()
	appCfg := p.appConfigSnapshot()
	pluginCfg := p.Config()
	status, _ := rt.Admin.Status(ctx)
	accounts, _ := rt.Admin.Accounts(ctx)
	accounts = redactAdminAccounts(accounts)
	cooldowns, _ := rt.Admin.Cooldowns(ctx)
	now := time.Now()
	seenCooldowns := make(map[string]struct{}, len(cooldowns))
	for _, cd := range cooldowns {
		seenCooldowns[strings.ToLower(cd.AccountID)+"|"+cd.Scope] = struct{}{}
	}
	for _, st := range rt.Pool().Status() {
		for sc, cd := range st.Cooldowns {
			if !cd.Active(now) {
				continue
			}
			key := strings.ToLower(st.ID) + "|" + sc
			if _, ok := seenCooldowns[key]; ok {
				continue
			}
			seenCooldowns[key] = struct{}{}
			modelID := sc
			channel := string(aistudio.ChannelPlayground)
			if sc == "*" {
				modelID = "*"
				channel = "all"
			} else if after, ok := strings.CutPrefix(sc, string(aistudio.ChannelBuild)+":"); ok {
				modelID = after
				channel = string(aistudio.ChannelBuild)
			} else if rt.Pool().AssistantModel(modelID) {
				channel = string(aistudio.ChannelAssistant)
			}
			cooldowns = append(cooldowns, api.AdminCooldown{
				AccountID:    st.ID,
				AccountLabel: st.Label,
				Channel:      channel,
				ModelID:      modelID,
				Scope:        sc,
				Until:        cd.Until,
				Reason:       cd.Reason,
			})
		}
	}
	activeReqs, _ := rt.Admin.Requests(ctx)
	models, _ := rt.Admin.CatalogModels(ctx)
	loginBrowser := rt.LoginBrowserStatus(true)
	return jsonManagementResponse(http.StatusOK, map[string]any{
		"status":                     status,
		"accounts":                   accounts,
		"cooldowns":                  cooldowns,
		"active_requests":            activeReqs,
		"models_count":               len(models),
		"waa_backend":                appCfg.WAABackend,
		"data_dir":                   pluginCfg.DataDir,
		"accounts_dir":               appCfg.AuthStates,
		"login_browser_mode":         loginBrowser.Mode,
		"active_login_browser":       loginBrowser.ActiveBrowser,
		"camoufox_available":         loginBrowser.CamoufoxAvailable,
		"camoufox_binary":            loginBrowser.CamoufoxBinary,
		"camoufox_version":           loginBrowser.CamoufoxVersion,
		"camoufox_source":            loginBrowser.CamoufoxSource,
		"camoufox_builtin":           loginBrowser.CamoufoxBuiltin,
		"camoufox_same_major":        loginBrowser.CamoufoxSameMajor,
		"camoufox_bidi_stealth":      loginBrowser.CamoufoxBiDiStealth,
		"camoufox_has_windows_fonts": loginBrowser.CamoufoxHasWinFonts,
		"camoufox_warning":           loginBrowser.CamoufoxWarning,
		"camoufox_error":             loginBrowser.CamoufoxError,
		"chrome_available":           loginBrowser.ChromeAvailable,
		"chrome_binary":              loginBrowser.ChromeBinary,
		"enable_assistant_models":    appCfg.EnableAssistantModels,
	})
}

func jsonManagementResponse(status int, payload any) pluginapi.ManagementResponse {
	raw, _ := json.Marshal(payload)
	return pluginapi.ManagementResponse{
		StatusCode: status,
		Headers: http.Header{
			"Content-Type": []string{"application/json; charset=utf-8"},
		},
		Body: raw,
	}
}
