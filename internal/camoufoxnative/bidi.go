package camoufoxnative

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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
