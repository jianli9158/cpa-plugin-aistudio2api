package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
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

type scriptedFailoverService struct {
	mu       sync.Mutex
	attempts []string
	models   []aistudio.Model
	handler  func(ctx context.Context, req aistudio.GenerateRequest) (<-chan aistudio.Event, error)
}

func (s *scriptedFailoverService) Models(context.Context) ([]aistudio.Model, error) {
	return s.models, nil
}
func (s *scriptedFailoverService) CountTokens(context.Context, aistudio.TokenCountRequest) (aistudio.TokenCount, error) {
	return aistudio.TokenCount{}, nil
}
func (s *scriptedFailoverService) Generate(ctx context.Context, req aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	s.mu.Lock()
	s.attempts = append(s.attempts, req.AccountID)
	s.mu.Unlock()
	return s.handler(ctx, req)
}
func (s *scriptedFailoverService) RefreshAccountModels(context.Context, string, bool) ([]aistudio.Model, error) {
	return nil, nil
}
func (s *scriptedFailoverService) RefreshAccountState(context.Context, string, bool) (aistudio.AccountRefresh, error) {
	return aistudio.AccountRefresh{}, nil
}
func (s *scriptedFailoverService) ReclaimExpiredResources(context.Context) error { return nil }
func (s *scriptedFailoverService) CachedModels() []aistudio.Model                { return s.models }

func newTierTestAccount(t *testing.T, id string, tier aistudio.BenefitTier, models []aistudio.Model) *aistudio.Account {
	t.Helper()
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
		BenefitTier:  tier,
		Config:       aistudio.DefaultAccountConfig(id),
		Models:       models,
	}
}

func snapshotRegistryLogs(requests *requestRegistry) []api.AdminLog {
	requests.mu.Lock()
	defer requests.mu.Unlock()
	return append([]api.AdminLog(nil), requests.logs...)
}

func countSwitchWarnings(logs []api.AdminLog) int {
	n := 0
	for _, entry := range logs {
		if entry.Message == "账号切换" {
			n++
		}
	}
	return n
}

// TestSingleEligibleTierAccountSkipsFirstEventTimeoutAndSuppressesFalseSwitch verifies that when
// only 1 Pro account supports a paid model alongside Free accounts:
//  1. first_event_timeout does NOT kill the sole eligible account (no failover target exists).
//  2. A retryable failure on that sole eligible account does NOT emit a bogus "账号切换" warning.
func TestSingleEligibleTierAccountSkipsFirstEventTimeoutAndSuppressesFalseSwitch(t *testing.T) {
	proModel := aistudio.Model{
		ID:          "gemini-4-neon",
		Name:        "Gemini 4 Neon",
		Methods:     []string{"generateContent"},
		Paid:        true,
		AccessModes: []int64{1, 3},
	}
	proAcc := newTierTestAccount(t, "pro@example.com", aistudio.BenefitTierPro, []aistudio.Model{proModel})
	free1 := newTierTestAccount(t, "free-1@example.com", aistudio.BenefitTierFree, []aistudio.Model{proModel})
	free2 := newTierTestAccount(t, "free-2@example.com", aistudio.BenefitTierFree, []aistudio.Model{proModel})
	accounts := []*aistudio.Account{proAcc, free1, free2}

	pool := aistudio.NewAccountPool(accounts, 2)
	for _, acc := range accounts {
		if err := pool.SetCatalog(acc.ID, acc.BenefitTier, acc.Models); err != nil {
			t.Fatalf("SetCatalog(%s): %v", acc.ID, err)
		}
	}
	requests := newRequestRegistry()
	workers := newAccountWorkerManager(pool, accounts, requests, "", "", 5*time.Second, 3, 3, 3)
	defer workers.Close()
	now := time.Now().UnixNano()
	for _, acc := range accounts {
		w := workers.accounts[acc.ID]
		w.worker = &fakeManagedWorker{state: acc.StorageState}
		w.warm.Store(true)
		w.readyAt.Store(now)
	}

	failMode := false
	fakeSvc := &scriptedFailoverService{
		models: []aistudio.Model{proModel},
		handler: func(ctx context.Context, req aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
			if failMode {
				return nil, &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusInternalServerError, Message: "transient 500"}
			}
			ch := make(chan aistudio.Event, 2)
			go func() {
				defer close(ch)
				timer := time.NewTimer(160 * time.Millisecond)
				defer timer.Stop()
				select {
				case <-ctx.Done():
					ch <- aistudio.Event{Kind: aistudio.EventError, Err: context.Cause(ctx)}
					return
				case <-timer.C:
				}
				ch <- aistudio.Event{Kind: aistudio.EventText, Text: "SINGLE-PRO-OK"}
				ch <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "STOP"}
			}()
			return ch, nil
		},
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
		firstEventTimeout: 60 * time.Millisecond,
	})

	// 1. Slow response (> 60ms firstEventTimeout) on the sole eligible Pro account must succeed.
	softCtx := WithPinnedAccountID(t.Context(), proAcc.ID)
	stream, err := svc.Generate(softCtx, aistudio.GenerateRequest{
		Model:     "gemini-4-neon",
		AccountID: proAcc.ID,
		Contents:  []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "compare Raft and Paxos"}}}},
	})
	if err != nil {
		t.Fatalf("Generate setup failed: %v", err)
	}
	var gotText string
	for ev := range stream {
		if ev.Kind == aistudio.EventError {
			t.Fatalf("sole eligible Pro account should not be killed by first_event_timeout, got: %v", ev.Err)
		}
		if ev.Kind == aistudio.EventText {
			gotText += ev.Text
		}
	}
	if gotText != "SINGLE-PRO-OK" {
		t.Fatalf("expected SINGLE-PRO-OK, got %q", gotText)
	}
	if got := countSwitchWarnings(snapshotRegistryLogs(requests)); got != 0 {
		t.Fatalf("expected 0 switch warnings, got %d", got)
	}

	// 2. Retryable 500 on the sole eligible Pro account must not attempt Free accounts or emit "账号切换".
	fakeSvc.mu.Lock()
	fakeSvc.attempts = nil
	fakeSvc.mu.Unlock()
	failMode = true

	errStream, err := svc.Generate(softCtx, aistudio.GenerateRequest{
		Model:     "gemini-4-neon",
		AccountID: proAcc.ID,
		Contents:  []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "retryable 500"}}}},
	})
	if err != nil {
		t.Fatalf("Generate setup failed: %v", err)
	}
	var gotErr error
	for ev := range errStream {
		if ev.Kind == aistudio.EventError {
			gotErr = ev.Err
		}
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "transient 500") {
		t.Fatalf("expected transient 500 error, got %v", gotErr)
	}
	fakeSvc.mu.Lock()
	attempts := append([]string(nil), fakeSvc.attempts...)
	fakeSvc.mu.Unlock()
	if !slices.Equal(attempts, []string{proAcc.ID}) {
		t.Fatalf("expected only sole Pro account attempted, got %v", attempts)
	}
	if got := countSwitchWarnings(snapshotRegistryLogs(requests)); got != 0 {
		t.Fatalf("expected 0 bogus 账号切换 warnings when no other eligible account exists, got %d", got)
	}
}

// TestMultiEligibleAccountsUseFirstEventTimeoutThenExemptLastCandidate verifies that with 2 Pro
// accounts + 1 Free account, attempt 1 arms first_event_timeout and fails over cleanly to the
// second Pro account (logging "账号切换"), and the final eligible Pro account is then exempted from
// short first_event_timeout so slow thinking completes instead of dying needlessly.
func TestMultiEligibleAccountsUseFirstEventTimeoutThenExemptLastCandidate(t *testing.T) {
	proModel := aistudio.Model{
		ID:          "gemini-4-neon",
		Name:        "Gemini 4 Neon",
		Methods:     []string{"generateContent"},
		Paid:        true,
		AccessModes: []int64{1, 3},
	}
	proA := newTierTestAccount(t, "pro-a@example.com", aistudio.BenefitTierPro, []aistudio.Model{proModel})
	proB := newTierTestAccount(t, "pro-b@example.com", aistudio.BenefitTierPro, []aistudio.Model{proModel})
	free := newTierTestAccount(t, "free@example.com", aistudio.BenefitTierFree, []aistudio.Model{proModel})
	accounts := []*aistudio.Account{proA, proB, free}

	pool := aistudio.NewAccountPool(accounts, 2)
	for _, acc := range accounts {
		if err := pool.SetCatalog(acc.ID, acc.BenefitTier, acc.Models); err != nil {
			t.Fatalf("SetCatalog(%s): %v", acc.ID, err)
		}
	}
	requests := newRequestRegistry()
	workers := newAccountWorkerManager(pool, accounts, requests, "", "", 5*time.Second, 3, 3, 3)
	defer workers.Close()
	now := time.Now().UnixNano()
	for _, acc := range accounts {
		w := workers.accounts[acc.ID]
		w.worker = &fakeManagedWorker{state: acc.StorageState}
		w.warm.Store(true)
		w.readyAt.Store(now)
	}

	fakeSvc := &scriptedFailoverService{
		models: []aistudio.Model{proModel},
		handler: func(ctx context.Context, req aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
			ch := make(chan aistudio.Event, 2)
			if req.AccountID == proA.ID {
				go func() {
					defer close(ch)
					<-ctx.Done()
					ch <- aistudio.Event{Kind: aistudio.EventError, Err: context.Cause(ctx)}
				}()
				return ch, nil
			}
			// proB is the last eligible account and responds after 150ms (> 60ms firstEventTimeout).
			go func() {
				defer close(ch)
				timer := time.NewTimer(150 * time.Millisecond)
				defer timer.Stop()
				select {
				case <-ctx.Done():
					ch <- aistudio.Event{Kind: aistudio.EventError, Err: context.Cause(ctx)}
					return
				case <-timer.C:
				}
				ch <- aistudio.Event{Kind: aistudio.EventText, Text: "LAST-PRO-OK"}
				ch <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "STOP"}
			}()
			return ch, nil
		},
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
		firstEventTimeout: 60 * time.Millisecond,
	})

	softCtx := WithPinnedAccountID(t.Context(), proA.ID)
	stream, err := svc.Generate(softCtx, aistudio.GenerateRequest{
		Model:     "gemini-4-neon",
		AccountID: proA.ID,
		Contents:  []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hello"}}}},
	})
	if err != nil {
		t.Fatalf("Generate setup failed: %v", err)
	}
	var gotText string
	for ev := range stream {
		if ev.Kind == aistudio.EventError {
			t.Fatalf("expected failover to proB and completion without timeout kill, got: %v", ev.Err)
		}
		if ev.Kind == aistudio.EventText {
			gotText += ev.Text
		}
	}
	if gotText != "LAST-PRO-OK" {
		t.Fatalf("expected LAST-PRO-OK, got %q", gotText)
	}
	fakeSvc.mu.Lock()
	attempts := append([]string(nil), fakeSvc.attempts...)
	fakeSvc.mu.Unlock()
	if !slices.Equal(attempts, []string{proA.ID, proB.ID}) {
		t.Fatalf("expected attempts [%s, %s], got %v", proA.ID, proB.ID, attempts)
	}
	if got := countSwitchWarnings(snapshotRegistryLogs(requests)); got != 1 {
		t.Fatalf("expected exactly 1 账号切换 warning, got %d", got)
	}
}
