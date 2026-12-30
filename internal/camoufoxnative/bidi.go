package camoufoxnative

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const bidiCommandTimeout = 60 * time.Second

type bidiClient struct {
	connection        *websocket.Conn
	writeLock         sync.Mutex
	mu                sync.Mutex
	nextID            int
	pending           map[int]bidiPending
	failure           error
	done              chan struct{}
	accessTokenStatus atomic.Int64
	denials           map[string]*AccessDenial
	browser           *browserProcess
	writeErr          error
}

type bidiPending struct {
	method   string
	response chan bidiResponse
}

type bidiResponse struct {
	result map[string]any
	err    error
}

type bidiCommandError struct {
	method  string
	code    string
	message string
}

func (err *bidiCommandError) Error() string {
	return fmt.Sprintf("BiDi %s 失败: %s", err.method, err.code+": "+err.message)
}

func commandErrorContains(err error, text string) bool {
	var command *bidiCommandError
	return errors.As(err, &command) && strings.Contains(command.message, text)
}

func newBiDiClient(connection *websocket.Conn, browser *browserProcess) *bidiClient {
	client := &bidiClient{
		connection: connection,
		pending:    make(map[int]bidiPending),
		done:       make(chan struct{}),
		denials:    make(map[string]*AccessDenial),
		browser:    browser,
	}
	go client.read()
	return client
}

func isCleanupCommand(method string) bool {
	switch method {
	case "session.end", "browser.close", "browsingContext.close", "session.unsubscribe":
		return true
	default:
		return false
	}
}

func (client *bidiClient) command(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmdCtx, cancel := context.WithTimeout(ctx, bidiCommandTimeout)
	defer cancel()
	response := make(chan bidiResponse, 1)

	client.mu.Lock()
	if !isCleanupCommand(method) {
		for _, denial := range client.denials {
			if denial != nil {
				client.mu.Unlock()
				return nil, denial
			}
		}
	}
	if client.failure != nil {
		failure := client.failure
		client.mu.Unlock()
		return nil, failure
	}
	client.nextID++
	id := client.nextID
	client.pending[id] = bidiPending{method: method, response: response}
	client.mu.Unlock()

	if err := client.write(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		client.mu.Lock()
		if client.writeErr == nil {
			client.writeErr = err
		}
		client.mu.Unlock()
		_ = client.connection.Close()
		select {
		case result := <-response:
			return nil, result.err
		case <-cmdCtx.Done():
			client.forget(id)
			return nil, err
		}
	}
	select {
	case result := <-response:
		return result.result, result.err
	case <-cmdCtx.Done():
		client.forget(id)
		return nil, cmdCtx.Err()
	}
}

func (client *bidiClient) write(message map[string]any) error {
	client.writeLock.Lock()
	defer client.writeLock.Unlock()
	if err := client.connection.SetWriteDeadline(time.Now().Add(bidiCommandTimeout)); err != nil {
		return err
	}
	return client.connection.WriteJSON(message)
}

func (client *bidiClient) forget(id int) {
	client.mu.Lock()
	delete(client.pending, id)
	client.mu.Unlock()
}

func (client *bidiClient) read() {
	for {
		var message map[string]any
		if err := client.connection.ReadJSON(&message); err != nil {
			client.fail(err)
			return
		}
		if id, ok := number(message["id"]); ok {
			client.respond(int(id), message)
			continue
		}
		client.observe(message)
	}
}

func (client *bidiClient) respond(id int, message map[string]any) {
	client.mu.Lock()
	pending, ok := client.pending[id]
	delete(client.pending, id)
	client.mu.Unlock()
	if !ok {
		return
	}
	if message["type"] != "success" {
		code, _ := message["error"].(string)
		detail, _ := message["message"].(string)
		pending.response <- bidiResponse{err: &bidiCommandError{method: pending.method, code: code, message: detail}}
		return
	}
	result, _ := message["result"].(map[string]any)
	pending.response <- bidiResponse{result: result}
}

func (client *bidiClient) fail(err error) {
	client.mu.Lock()
	if client.writeErr != nil {
		err = client.writeErr
	}
	client.mu.Unlock()
	failure := client.browser.exitFailure(browserExitWait)
	if failure == nil {
		failure = fmt.Errorf("BiDi 连接已断开: %w", err)
	}
	client.mu.Lock()
	client.failure = failure
	pending := client.pending
	client.pending = map[int]bidiPending{}
	client.mu.Unlock()
	close(client.done)
	for _, item := range pending {
		item.response <- bidiResponse{err: failure}
	}
}

func (client *bidiClient) observe(message map[string]any) {
	method, _ := message["method"].(string)
	params, _ := message["params"].(map[string]any)
	switch method {
	case "browsingContext.navigationStarted":
		rawURL, _ := params["url"].(string)
		contextID, _ := params["context"].(string)
		if parsed, err := url.Parse(rawURL); err == nil {
			if denial := PageDenial(parsed); denial != nil {
				client.mu.Lock()
				client.denials[contextID] = denial
				client.mu.Unlock()
			}
		}
	case "network.responseCompleted":
		request, _ := params["request"].(map[string]any)
		rawURL, _ := request["url"].(string)
		requestMethod, _ := request["method"].(string)
		if requestMethod != http.MethodPost {
			return
		}
		parsed, err := url.Parse(rawURL)
		if err != nil {
			return
		}
		if !strings.EqualFold(parsed.Hostname(), "alkalimakersuite-pa.clients6.google.com") || parsed.Path != accessTokenPath {
			return
		}
		response, _ := params["response"].(map[string]any)
		if status, ok := number(response["status"]); ok {
			client.accessTokenStatus.Store(int64(status))
		}
	}
}

func (client *bidiClient) evaluate(ctx context.Context, contextID, expression string) (map[string]any, error) {
	result, err := client.command(ctx, "script.evaluate", map[string]any{
		"expression":   expression,
		"target":       map[string]any{"context": contextID},
		"awaitPromise": true,
	})
	if err != nil {
		return nil, err
	}
	if result["type"] == "exception" {
		encoded, _ := json.Marshal(result)
		return nil, fmt.Errorf("页面表达式异常: %s", encoded)
	}
	remote, _ := result["result"].(map[string]any)
	return remote, nil
}

func (client *bidiClient) evaluateString(ctx context.Context, contextID, expression string) (string, error) {
	result, err := client.evaluate(ctx, contextID, expression)
	if err != nil {
		return "", err
	}
	value, _ := result["value"].(string)
	return value, nil
}

// installCookies 按 storage state 顺序与分区将已有账户的 Cookie 恢复进隔离 Camoufox（用于隔离重登与账户验证页复用同一会话）
func (client *bidiClient) installCookies(ctx context.Context, cookies []storageCookie) error {
	nowSec := float64(time.Now().Unix())
	for _, item := range cookies {
		if item.Name == "" || item.Domain == "" {
			continue
		}
		if item.Expires > 0 && item.Expires <= nowSec {
			continue
		}
		path := item.Path
		if path == "" {
			path = "/"
		}
		cookie := map[string]any{
			"name":     item.Name,
			"value":    map[string]any{"type": "string", "value": item.Value},
			"domain":   item.Domain,
			"path":     path,
			"httpOnly": item.HTTPOnly,
			"secure":   item.Secure,
		}
		if item.Expires > 0 {
			cookie["expiry"] = int64(math.Floor(item.Expires))
		}
		sameSite := strings.ToLower(strings.TrimSpace(item.SameSite))
		if sameSite == "strict" || sameSite == "lax" || (sameSite == "none" && item.Secure) {
			cookie["sameSite"] = sameSite
		}
		params := map[string]any{"cookie": cookie}
		if item.PartitionKey != "" {
			sourceOrigin := item.PartitionKey
			if strings.HasPrefix(sourceOrigin, "(") && strings.HasSuffix(sourceOrigin, ")") {
				parts := strings.Split(sourceOrigin[1:len(sourceOrigin)-1], ",")
				if len(parts) >= 2 && (parts[0] == "http" || parts[0] == "https") && parts[1] != "" {
					sourceOrigin = parts[0] + "://" + parts[1]
					if len(parts) >= 3 && parts[2] != "" {
						if _, portErr := strconv.Atoi(parts[2]); portErr == nil {
							sourceOrigin += ":" + parts[2]
						}
					}
				}
			} else if parsed, err := url.Parse(sourceOrigin); err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != "" {
				sourceOrigin = parsed.Scheme + "://" + parsed.Host
			}
			params["partition"] = map[string]any{
				"type":         "storageKey",
				"sourceOrigin": sourceOrigin,
			}
		}
		if _, err := client.command(ctx, "storage.setCookie", params); err != nil {
			if ctx.Err() != nil || loginBrowserExit(err) != nil {
				return fmt.Errorf("写入 Cookie %s: %w", item.Name, err)
			}
			slog.Warn("跳过无法恢复的 Cookie", "name", item.Name, "domain", item.Domain, "partition_key", item.PartitionKey, "error", err)
			continue
		}
	}
	return nil
}

const localStorageSandbox = "aistudio2api-storage"

// installLocalStorage 在站点脚本执行前按 origin 恢复已有账户的 localStorage
func (client *bidiClient) installLocalStorage(ctx context.Context, contextID string, origins []storageOrigin) error {
	values := make(map[string]map[string]string, len(origins))
	for _, origin := range origins {
		if len(origin.LocalStorage) == 0 {
			continue
		}
		items := make(map[string]string, len(origin.LocalStorage))
		for _, item := range origin.LocalStorage {
			items[item.Name] = item.Value
		}
		values[origin.Origin] = items
	}
	if len(values) == 0 {
		return nil
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return err
	}
	function := fmt.Sprintf(`() => {
  const all = %s;
  const current = all[location.origin];
  if (!current) return;
  for (const [name, value] of Object.entries(current)) {
    if (localStorage.getItem(name) === null) localStorage.setItem(name, value);
  }
}`, encoded)
	if _, err := client.command(ctx, "script.addPreloadScript", map[string]any{
		"functionDeclaration": function,
		"contexts":            []string{contextID},
		"sandbox":             localStorageSandbox,
	}); err != nil {
		return fmt.Errorf("安装 localStorage preload: %w", err)
	}
	return nil
}

func remoteBytesValue(raw any) string {
	value, _ := raw.(map[string]any)
	if value == nil {
		return ""
	}
	text, _ := value["value"].(string)
	if value["type"] == "base64" {
		decoded, err := base64.StdEncoding.DecodeString(text)
		if err == nil {
			return string(decoded)
		}
	}
	return text
}

func retryablePageEvaluation(err error) bool {
	if err == nil {
		return false
	}
	var cmdErr *bidiCommandError
	if errors.As(err, &cmdErr) {
		switch cmdErr.code {
		case "no such node", "no such frame", "unknown error":
			return !strings.Contains(cmdErr.message, "Browsing context got discarded")
		}
		if strings.Contains(cmdErr.message, "AbortError") ||
			strings.Contains(cmdErr.message, "Actor") ||
			strings.Contains(cmdErr.message, "destroyed") {
			return true
		}
	}
	msg := err.Error()
	return strings.Contains(msg, "页面表达式异常") || strings.Contains(msg, "NS_ERROR_ABORT")
}

func waitContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
