package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

type fakeManagedWorker struct {
	state aistudio.StorageState
}

func (f *fakeManagedWorker) Prepare(context.Context, aistudio.ProtectedRequest) (aistudio.PreparedProtectedRequest, error) {
	return aistudio.PreparedProtectedRequest{}, nil
}
func (f *fakeManagedWorker) BrowserStorageState(context.Context) (aistudio.StorageState, error) {
	return f.state, nil
}
func (f *fakeManagedWorker) SendProtected(context.Context, aistudio.ProtectedRequest) (*aistudio.RPCResponse, error) {
	return nil, nil
}
func (f *fakeManagedWorker) ProtocolHeaders(context.Context, string) (http.Header, error) {
	return http.Header{}, nil
}
func (f *fakeManagedWorker) MergeSetCookieHeaders(context.Context, []string, string) error { return nil }
func (f *fakeManagedWorker) PageCatalog() camoufoxnative.PageCatalog                       { return camoufoxnative.PageCatalog{} }
func (f *fakeManagedWorker) PageModel() string                                             { return "gemini-3.8-flash" }
func (f *fakeManagedWorker) PageLoadedAt() time.Time                                       { return time.Now() }
func (f *fakeManagedWorker) IsSpiderMonkey() bool                                          { return true }
func (f *fakeManagedWorker) RotateSessionCookies(context.Context) (aistudio.RotateCookiesResult, error) {
	return aistudio.RotateCookiesResult{}, nil
}
func (f *fakeManagedWorker) TakeReceivedCookies() []aistudio.CookieBatch { return nil }
func (f *fakeManagedWorker) Reload(context.Context) error                { return nil }
func (f *fakeManagedWorker) State() aistudio.WorkerState                 { return aistudio.WorkerState{Phase: "ready"} }
func (f *fakeManagedWorker) Retire()                                     {}
func (f *fakeManagedWorker) Close() error                                { return nil }

type fakeFailoverService struct {
	mu       sync.Mutex
	attempts []string
	stallID  string
	reply    string
}

func (f *fakeFailoverService) Models(context.Context) ([]aistudio.Model, error) {
	return []aistudio.Model{{ID: "gemini-3.8-flash", Name: "Gemini 3.8 Flash", Methods: []string{"generateContent"}}}, nil
}

func (f *fakeFailoverService) CountTokens(context.Context, aistudio.TokenCountRequest) (aistudio.TokenCount, error) {
	return aistudio.TokenCount{}, nil
}

func (f *fakeFailoverService) Generate(ctx context.Context, req aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	f.mu.Lock()
	f.attempts = append(f.attempts, req.AccountID)
	f.mu.Unlock()

	ch := make(chan aistudio.Event, 2)
	if req.AccountID == f.stallID {
		go func() {
			<-ctx.Done()
			ch <- aistudio.Event{Kind: aistudio.EventError, Err: context.Cause(ctx)}
			close(ch)
		}()
		return ch, nil
	}
	ch <- aistudio.Event{Kind: aistudio.EventText, Text: f.reply}
	ch <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "STOP"}
	close(ch)
	return ch, nil
}

func (f *fakeFailoverService) RefreshAccountModels(context.Context, string, bool) ([]aistudio.Model, error) {
	return nil, nil
}

func (f *fakeFailoverService) RefreshAccountState(context.Context, string, bool) (aistudio.AccountRefresh, error) {
	return aistudio.AccountRefresh{}, nil
}

func (f *fakeFailoverService) ReclaimExpiredResources(context.Context) error { return nil }
func (f *fakeFailoverService) CachedModels() []aistudio.Model                { return nil }

// TestSoftPinnedAccountFailsOverOnFirstEventTimeout verifies that CPA-soft-pinned
// requests (via WithPinnedAccountID) try the pinned account first and cleanly fail
// over to another healthy pool account when the pinned account stalls past
// first_event_timeout, while explicitly hard-pinned requests stay strictly pinned.
func TestSoftPinnedAccountFailsOverOnFirstEventTimeout(t *testing.T) {
	makeAccount := func(id string) *aistudio.Account {
		dir := filepath.Join(t.TempDir(), id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		storagePath := filepath.Join(dir, "storage-state.json")
		stateJSON := `{"cookies":[{"name":"SAPISID","value":"v","domain":".google.com","path":"/","expires":-1,"secure":true,"sameSite":"Lax"},{"name":"__Secure-1PAPISID","value":"v","domain":".google.com","path":"/","expires":-1,"secure":true,"sameSite":"Lax"},{"name":"__Secure-3PAPISID","value":"v","domain":".google.com","path":"/","expires":-1,"secure":true,"sameSite":"Lax"}],"origins":[]}`
		if err := os.WriteFile(storagePath, []byte(stateJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		loaded, err := aistudio.LoadStorageState(storagePath)
		if err != nil {
			t.Fatal(err)
		}
		return &aistudio.Account{
			ID:           id,
			Directory:    dir,
			StoragePath:  storagePath,
			RuntimePath:  filepath.Join(dir, "runtime-state.json"),
			StorageState: loaded,
			State:        aistudio.AccountReady,
			Config:       aistudio.DefaultAccountConfig(id),
			Models:       []aistudio.Model{{ID: "gemini-3.8-flash", Name: "Gemini 3.8 Flash", Methods: []string{"generateContent"}}},
		}
	}
	acctA := makeAccount("acct-a@example.com")
	acctB := makeAccount("acct-b@example.com")
	pool := aistudio.NewAccountPool([]*aistudio.Account{acctA, acctB}, 2)
	requests := newRequestRegistry()
	workers := newAccountWorkerManager(pool, []*aistudio.Account{acctA, acctB}, requests, "", "", 5*time.Second, 2, 2, 2)
	defer workers.Close()
	now := time.Now().UnixNano()
	for _, acc := range []*aistudio.Account{acctA, acctB} {
		w := workers.accounts[acc.ID]
		w.worker = &fakeManagedWorker{state: acc.StorageState}
		w.warm.Store(true)
		w.readyAt.Store(now)
	}

	fakeSvc := &fakeFailoverService{
		stallID: acctA.ID,
		reply:   "FAILOVER-B-OK",
	}
	lifecycle, cancelLifecycle := context.WithCancel(t.Context())
	defer cancelLifecycle()

	svc := newTrackedService(lifecycle, fakeSvc, pool, requests, workers, 5*time.Second)
	svc.proxies = aistudio.NewProxyPool(pool, nil)
	dataCtx, dataCancel := context.WithCancel(lifecycle)
	defer dataCancel()
	svc.dataContext = dataCtx
	svc.dataCancel = dataCancel
	svc.state.Store(serviceRunning)
	svc.firstEventPolicy.Store(&firstEventPolicy{
		firstEventTimeout: 80 * time.Millisecond,
	})

	// 1. Soft-pinned request (WithPinnedAccountID + request.AccountID set as in runtimeManager.Generate):
	//    must try acctA first, time out at 80ms, and fail over to acctB.
	softCtx := WithPinnedAccountID(t.Context(), acctA.ID)
	stream, err := svc.Generate(softCtx, aistudio.GenerateRequest{
		Model:     "gemini-3.8-flash",
		AccountID: acctA.ID,
		Contents:  []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("soft-pinned Generate setup failed: %v", err)
	}
	var gotText string
	for ev := range stream {
		if ev.Kind == aistudio.EventError {
			t.Fatalf("expected soft-pinned request to fail over to acctB, got error: %v", ev.Err)
		}
		if ev.Kind == aistudio.EventText {
			gotText += ev.Text
		}
	}
	if gotText != "FAILOVER-B-OK" {
		t.Fatalf("expected reply %q from acctB, got %q", "FAILOVER-B-OK", gotText)
	}
	fakeSvc.mu.Lock()
	gotAttempts := append([]string(nil), fakeSvc.attempts...)
	fakeSvc.attempts = nil
	fakeSvc.mu.Unlock()
	if len(gotAttempts) != 2 || gotAttempts[0] != acctA.ID || gotAttempts[1] != acctB.ID {
		t.Fatalf("expected attempt order [%s, %s], got %v", acctA.ID, acctB.ID, gotAttempts)
	}

	// 2. Explicitly hard-pinned request (request.AccountID without WithPinnedAccountID):
	//    must stay strictly pinned to acctA and surface DeadlineExceeded.
	hardStream, err := svc.Generate(t.Context(), aistudio.GenerateRequest{
		Model:     "gemini-3.8-flash",
		AccountID: acctA.ID,
		Contents:  []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("hard-pinned Generate setup failed: %v", err)
	}
	var hardErr error
	for ev := range hardStream {
		if ev.Kind == aistudio.EventError {
			hardErr = ev.Err
		}
	}
	if !errors.Is(hardErr, context.DeadlineExceeded) {
		t.Fatalf("expected hard-pinned request to fail with DeadlineExceeded on acctA, got %v", hardErr)
	}
	fakeSvc.mu.Lock()
	hardAttempts := append([]string(nil), fakeSvc.attempts...)
	fakeSvc.mu.Unlock()
	if len(hardAttempts) != 1 || hardAttempts[0] != acctA.ID {
		t.Fatalf("expected hard-pinned attempts [%s], got %v", acctA.ID, hardAttempts)
	}
}
