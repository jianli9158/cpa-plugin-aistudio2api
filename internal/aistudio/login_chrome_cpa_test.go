package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestWaitForDevToolsActivePortWithGrace_DeElevatedChildReadyAfterLauncherExit(t *testing.T) {
	userDataDir := t.TempDir()
	var exited atomic.Bool
	waitDone := make(chan struct{})

	// Simulate elevated Windows Chrome exiting right after spawning de-elevated child
	exited.Store(true)
	close(waitDone)

	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = os.WriteFile(filepath.Join(userDataDir, "DevToolsActivePort"), []byte("54321\n/devtools/browser/abc-123\n"), 0o600)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	port, detached, err := waitForDevToolsActivePortWithGrace(ctx, userDataDir, &exited, waitDone, func() error { return nil }, 2*time.Second)
	if err != nil {
		t.Fatalf("expected de-elevated browser port to succeed after launcher exit, got error: %v", err)
	}
	if port != 54321 {
		t.Fatalf("expected port 54321, got %d", port)
	}
	if !detached {
		t.Fatalf("expected detached=true when launcher already exited before DevToolsActivePort appeared")
	}
}

func TestWaitForDevToolsActivePortWithGrace_FailsWhenNeverReady(t *testing.T) {
	userDataDir := t.TempDir()
	var exited atomic.Bool
	waitDone := make(chan struct{})
	exitErr := errors.New("exit status 1")

	exited.Store(true)
	close(waitDone)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	_, _, err := waitForDevToolsActivePortWithGrace(ctx, userDataDir, &exited, waitDone, func() error { return exitErr }, 250*time.Millisecond)
	if err == nil {
		t.Fatal("expected error when launcher exits and DevToolsActivePort never appears")
	}
	if !strings.Contains(err.Error(), "exit status 1") {
		t.Fatalf("expected error to include exit detail, got: %v", err)
	}
}

func TestWaitForDevToolsActivePortWithGrace_DirectChildReady(t *testing.T) {
	userDataDir := t.TempDir()
	var exited atomic.Bool
	waitDone := make(chan struct{})

	if err := os.WriteFile(filepath.Join(userDataDir, "DevToolsActivePort"), []byte("61234\n/devtools/browser/xyz\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	port, detached, err := waitForDevToolsActivePortWithGrace(ctx, userDataDir, &exited, waitDone, nil, time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if port != 61234 || detached {
		t.Fatalf("expected port=61234, detached=false, got port=%d detached=%v", port, detached)
	}
}

func TestPrepareChromeProxyArgNormalizesSocks5h(t *testing.T) {
	got, stop, err := prepareChromeProxyArg("socks5h://127.0.0.1:1080")
	if err != nil {
		t.Fatalf("prepareChromeProxyArg(socks5h): %v", err)
	}
	if stop != nil {
		stop()
		t.Fatalf("expected no relay for unauthenticated socks5h")
	}
	if got != "socks5://127.0.0.1:1080" {
		t.Fatalf("expected socks5://127.0.0.1:1080, got %q", got)
	}

	gotHTTP, stopHTTP, err := prepareChromeProxyArg("http://127.0.0.1:7890")
	if err != nil || stopHTTP != nil || gotHTTP != "http://127.0.0.1:7890" {
		t.Fatalf("unexpected plain http proxy result: got=%q stop=%v err=%v", gotHTTP, stopHTTP != nil, err)
	}

	gotAuth, stopAuth, err := prepareChromeProxyArg("socks5h://user:pass@127.0.0.1:1080")
	if err != nil {
		t.Fatalf("prepareChromeProxyArg(auth socks5h): %v", err)
	}
	if stopAuth == nil {
		t.Fatalf("expected local relay for authenticated socks5h")
	}
	defer stopAuth()
	if !strings.HasPrefix(gotAuth, "socks5://127.0.0.1:") {
		t.Fatalf("expected local socks5 relay url, got %q", gotAuth)
	}
}

func TestCDPSessionPoolReusesConnectionAndRegistersStealthOnce(t *testing.T) {
	var dials atomic.Int32
	var addScriptCalls atomic.Int32
	var pageEnableCalls atomic.Int32
	var activeConns atomic.Int32
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		dials.Add(1)
		activeConns.Add(1)
		defer func() {
			activeConns.Add(-1)
			_ = conn.Close()
		}()
		for {
			var req struct {
				ID     int    `json:"id"`
				Method string `json:"method"`
			}
			if err := conn.ReadJSON(&req); err != nil {
				return
			}
			result := map[string]any{}
			switch req.Method {
			case "Page.enable":
				pageEnableCalls.Add(1)
			case "Page.addScriptToEvaluateOnNewDocument":
				addScriptCalls.Add(1)
				result["identifier"] = "1"
			case "Network.getAllCookies":
				result["cookies"] = []any{}
			case "Runtime.evaluate":
				result["result"] = map[string]any{"type": "string", "value": `{"ready":true,"hasPrompt":true,"email":"user@example.com"}`}
			}
			resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
			if err := conn.WriteMessage(websocket.TextMessage, resp); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	pool := newCDPSessionPool()
	defer pool.closeAll()

	ctx := t.Context()
	for range 8 {
		pool.ensureStealth(ctx, wsURL)
	}
	for range 3 {
		_, info, err := pool.inspectAIStudioPage(ctx, wsURL)
		if err != nil {
			t.Fatalf("inspectAIStudioPage failed: %v", err)
		}
		if info.Email != "user@example.com" {
			t.Fatalf("unexpected inspected email: %q", info.Email)
		}
	}

	if got := dials.Load(); got != 1 {
		t.Fatalf("expected single persistent CDP WebSocket dial, got %d", got)
	}
	if got := addScriptCalls.Load(); got != 1 {
		t.Fatalf("expected Page.addScriptToEvaluateOnNewDocument called once, got %d", got)
	}
	if got := pageEnableCalls.Load(); got != 1 {
		t.Fatalf("expected Page.enable called once, got %d", got)
	}
	if got := activeConns.Load(); got != 1 {
		t.Fatalf("expected CDP WebSocket to stay open during login session, got %d active", got)
	}
	pool.closeAll()
}

