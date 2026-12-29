package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestManager_TransientCooldownKeepsModelDiscoverable(t *testing.T) {
	previousCooldown := transientErrorCooldownSeconds.Load()
	transientErrorCooldownSeconds.Store(0)
	t.Cleanup(func() { transientErrorCooldownSeconds.Store(previousCooldown) })

	const model = "synthetic-discovery-model"
	hour := time.Hour
	fail := func(status int, retryAfter *time.Duration) Result {
		return Result{RetryAfter: retryAfter, Error: &Error{HTTPStatus: status, Message: "synthetic failure"}}
	}
	capacity := Result{Error: &Error{HTTPStatus: http.StatusTooManyRequests, Code: transientRateLimitErrorCode, Message: "at capacity"}}
	modelGone := Result{Error: &Error{HTTPStatus: http.StatusNotFound, Code: "model_not_found", Message: "model not found"}}
	forced := fail(520, nil)
	forced.Error.Code = ErrorCodeForceCooldown

	for _, tc := range []struct {
		name    string
		results []Result
		disable bool
		want    bool
	}{
		{name: "520", results: []Result{fail(520, nil)}, want: true},
		{name: "repeated transient failures", results: []Result{fail(520, &hour), fail(503, nil)}, want: true},
		{name: "forced cooldown on 520", results: []Result{forced}, want: true},
		{name: "capacity 429", results: []Result{capacity}, want: true},
		{name: "success after 520", results: []Result{fail(520, nil), {Success: true}}, want: true},
		{name: "unauthorized", results: []Result{fail(http.StatusUnauthorized, nil)}},
		{name: "forbidden", results: []Result{fail(http.StatusForbidden, nil)}},
		{name: "model not found", results: []Result{modelGone}},
		{name: "unclassified status", results: []Result{fail(599, nil)}},
		{name: "no status", results: []Result{fail(0, nil)}},
		{name: "520 then forbidden", results: []Result{fail(520, nil), fail(http.StatusForbidden, nil)}},
		{name: "long 520 then shorter forbidden", results: []Result{fail(520, &hour), fail(http.StatusForbidden, nil)}},
		{name: "forbidden then 520", results: []Result{fail(http.StatusForbidden, nil), fail(520, nil)}},
		{name: "forbidden then longer 520", results: []Result{fail(http.StatusForbidden, nil), fail(520, &hour)}},
		{name: "model not found then 520", results: []Result{modelGone, fail(520, nil)}},
		{name: "disabled during 520", results: []Result{fail(520, nil)}, disable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			reg := registry.GetGlobalRegistry()
			authID := "discovery-" + tc.name
			store := &recordingCooldownStateStore{}
			newManager := func() *Manager {
				t.Helper()
				m := NewManager(nil, nil, nil)
				m.SetCooldownStateStore(store)
				if _, errRegister := m.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); errRegister != nil {
					t.Fatalf("register auth: %v", errRegister)
				}
				reg.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: model}})
				return m
			}
			t.Cleanup(func() { reg.UnregisterClient(authID) })
			discoverable := func() bool { return openAIListedModelSet(reg.GetDiscoverableModels("openai"))[model] }

			m := newManager()
			for _, result := range tc.results {
				result.AuthID, result.Provider, result.Model = authID, "codex", model
				m.MarkResult(ctx, result)
			}
			if tc.disable {
				current, _ := m.GetByID(authID)
				current.Disabled = true
				current.Status = StatusDisabled
				if _, errUpdate := m.Update(ctx, current); errUpdate != nil {
					t.Fatalf("disable auth: %v", errUpdate)
				}
				m.ReconcileRegistryModelStates(ctx, authID)
			}
			if got := discoverable(); got != tc.want {
				t.Fatalf("discoverable = %v, want %v", got, tc.want)
			}
			if tc.disable {
				return
			}

			// A restart restores the cooldown and must restore its cause with it.
			current, _ := m.GetByID(authID)
			wantBlocked := !IsAuthAvailableForModel(current, model, time.Now())
			store.load = store.savedRecords()
			restarted := newManager()
			if errRestore := restarted.RestoreCooldownStates(ctx); errRestore != nil {
				t.Fatalf("restore cooldowns: %v", errRestore)
			}
			restarted.ReconcileRegistryModelStates(ctx, authID)
			restored, _ := restarted.GetByID(authID)
			if got := !IsAuthAvailableForModel(restored, model, time.Now()); got != wantBlocked {
				t.Fatalf("blocked after restart = %v, want %v", got, wantBlocked)
			}
			if got := discoverable(); got != tc.want {
				t.Fatalf("discoverable after restart = %v, want %v", got, tc.want)
			}
		})
	}
}
