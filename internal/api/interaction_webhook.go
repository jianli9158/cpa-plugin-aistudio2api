package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

const (
	// interactionWebhookTimeout 是单次 webhook 投递请求的超时时长
	interactionWebhookTimeout = 10 * time.Second
	// interactionWebhookWindow 是 webhook 事件投递失败后继续重试的时长
	interactionWebhookWindow = 24 * time.Hour
	// interactionWebhookMaxURIs 是单个交互请求允许配置的 webhook URI 数量上限
	interactionWebhookMaxURIs = 8
	// interactionWebhookMaxActive 是并发执行中的异步 webhook 重试投递协程上限
	interactionWebhookMaxActive = 64
)

// interactionWebhookConfig 是请求级 webhook 的地址与随事件返回的用户元数据
type interactionWebhookConfig struct {
	URIs         []string        `json:"uris"`
	UserMetadata json.RawMessage `json:"user_metadata"`
}

// interactionWebhookEvent 是按官方字段顺序编码的 webhook 事件信封
type interactionWebhookEvent struct {
	Type         string                 `json:"type"`
	Version      string                 `json:"version"`
	Timestamp    string                 `json:"timestamp"`
	Data         interactionWebhookData `json:"data"`
	UserMetadata json.RawMessage        `json:"user_metadata,omitempty"`
}

type interactionWebhookData struct {
	ID           string `json:"id"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

// interactionWebhookEvents 映射交互终态到 webhook 事件类型，incomplete 与 completed 共用 interaction.completed
var interactionWebhookEvents = map[string]string{
	"completed": "interaction.completed", "incomplete": "interaction.completed", "requires_action": "interaction.requires_action",
	"failed": "interaction.failed", "cancelled": "interaction.cancelled",
}

// webhookOutboundValidator 返回受管理员白名单与公网 IP 策略约束且禁止重定向的 Webhook 出站校验器
func (s *server) webhookOutboundValidator() outboundValidator {
	raw := ""
	if s != nil && s.config.AllowedWebhookHosts != nil {
		raw = s.config.AllowedWebhookHosts()
	}
	var egressProxy func() string
	if s != nil {
		egressProxy = s.config.EgressProxy
	}
	return outboundValidator{
		kind:             "webhook",
		configKey:        "allowed_webhook_hosts",
		allowlist:        ParseOutboundAllowlist(raw),
		requireAllowlist: true,
		allowRedirects:   false,
		egressProxy:      egressProxy,
		envProxy:         true,
	}
}

// validate 要求请求为后台交互、数量不超过上限且每个地址均通过管理员白名单与公网 IP 校验
func (config interactionWebhookConfig) validate(ctx context.Context, background bool, validator outboundValidator) error {
	if !background {
		return fmt.Errorf("webhook_config requires background to be true")
	}
	if len(config.URIs) > interactionWebhookMaxURIs {
		return fmt.Errorf("webhook_config.uris supports at most %d URIs", interactionWebhookMaxURIs)
	}
	for _, uri := range config.URIs {
		if _, _, err := validator.validateURL(ctx, uri); err != nil {
			return fmt.Errorf("webhook_config.uris %q: %w", uri, err)
		}
	}
	return nil
}

// sendInteractionWebhook 为每个配置地址异步投递交互终态事件，failure 为后台任务写出的 Gemini 错误 JSON
func (s *server) sendInteractionWebhook(config interactionWebhookConfig, id, status string, failure []byte) {
	event := interactionWebhookEvent{Type: interactionWebhookEvents[status], Version: "v1", Timestamp: time.Now().UTC().Format(time.RFC3339), Data: interactionWebhookData{ID: id}}
	var written struct {
		Error struct {
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"error"`
	}
	if status == "failed" && json.Unmarshal(failure, &written) == nil {
		event.Data.ErrorCode, event.Data.ErrorMessage = written.Error.Status, written.Error.Message
	}
	if rawJSONConfigured(config.UserMetadata) {
		event.UserMetadata = config.UserMetadata
	}
	body, _ := json.Marshal(event)
	messageID := newID("msg")
	seen := make(map[string]struct{}, len(config.URIs))
	for _, uri := range config.URIs {
		if _, dup := seen[uri]; dup {
			continue
		}
		seen[uri] = struct{}{}
		if s != nil && s.webhookSem != nil {
			select {
			case s.webhookSem <- struct{}{}:
				go func(target string) {
					defer func() { <-s.webhookSem }()
					s.deliverInteractionWebhook(target, messageID, body)
				}(uri)
			default:
				// 并发投递协程已达上限，放弃新增积压避免协程泄漏
			}
			continue
		}
		go s.deliverInteractionWebhook(uri, messageID, body)
	}
}

// deliverInteractionWebhook 以 webhook-id 与 webhook-timestamp 请求头 POST 事件，每次投递前重新按最新白名单与公网 IP 校验并禁止重定向，非 2xx 时指数退避重试，遇安全策略拒绝或插件关闭立即停止
func (s *server) deliverInteractionWebhook(uri, messageID string, body []byte) {
	lifecycleCtx := context.Background()
	if s != nil && s.config.Lifecycle != nil {
		lifecycleCtx = s.config.Lifecycle
	}
	deadline := time.Now().Add(interactionWebhookWindow)
	for delay := time.Second; ; delay = min(delay*2, time.Hour) {
		if lifecycleCtx.Err() != nil {
			return
		}
		validator := s.webhookOutboundValidator()
		if _, err := validator.validateURLPolicy(uri); err != nil {
			if errors.Is(err, errOutboundBlocked) {
				return
			}
		} else if transport, trErr := validator.newTransport(); trErr == nil {
			client := validator.newHTTPClientWithTransport(interactionWebhookTimeout, transport, nil)
			reqCtx, cancel := context.WithTimeout(lifecycleCtx, interactionWebhookTimeout)
			request, reqErr := http.NewRequestWithContext(reqCtx, http.MethodPost, uri, bytes.NewReader(body))
			var statusCode int
			var doErr error
			if reqErr == nil {
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("webhook-id", messageID)
				request.Header.Set("webhook-timestamp", strconv.FormatInt(time.Now().Unix(), 10))
				var response *http.Response
				response, doErr = client.Do(request)
				if doErr == nil {
					statusCode = response.StatusCode
					response.Body.Close()
				}
			}
			cancel()
			client.CloseIdleConnections()
			transport.CloseIdleConnections()
			if reqErr == nil {
				if doErr == nil && statusCode/100 == 2 {
					return
				}
				if doErr != nil && (errors.Is(doErr, errOutboundBlocked) || lifecycleCtx.Err() != nil) {
					return
				}
			}
		}
		if time.Now().Add(delay).After(deadline) {
			return
		}
		timer := time.NewTimer(delay)
		select {
		case <-lifecycleCtx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
