package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/json"
	proxyconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// TestCodexCatalogDuringUpstreamCooldown drives a real request into a failing
// upstream on the only route of a model, then reads the model lists.
func TestCodexCatalogDuringUpstreamCooldown(t *testing.T) {
	const model = "gpt-6.3-astra"

	for _, tc := range []struct {
		name          string
		status        int
		wantInCatalog bool
	}{
		{name: "transient 520", status: 520, wantInCatalog: true},
		{name: "transient 503", status: http.StatusServiceUnavailable, wantInCatalog: true},
		{name: "forbidden", status: http.StatusForbidden},
		{name: "not found", status: http.StatusNotFound},
		{name: "unclassified status", status: 599},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var upstreamCalls atomic.Int64
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upstreamCalls.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":{"message":"synthetic upstream failure"}}`))
			}))
			t.Cleanup(upstream.Close)

			cfg := &proxyconfig.Config{SDKConfig: sdkconfig.SDKConfig{APIKeys: []string{"test-key"}}}
			cfg.Client.Codex.EnableApplyPatch = true
			server := newTestServerWithConfig(t, cfg)
			manager := server.handlers.AuthManager
			manager.RegisterExecutor(executor.NewCodexExecutor(&proxyconfig.Config{}))

			authID := "codex-catalog-cooldown-" + strings.ReplaceAll(tc.name, " ", "-")
			if _, errRegister := manager.Register(context.Background(), &auth.Auth{
				ID:       authID,
				Provider: "codex",
				Status:   auth.StatusActive,
				Attributes: map[string]string{
					"api_key":  "synthetic-key",
					"base_url": upstream.URL,
				},
			}); errRegister != nil {
				t.Fatalf("register auth: %v", errRegister)
			}
			modelRegistry := registry.GetGlobalRegistry()
			modelRegistry.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: model, Object: "model", OwnedBy: "openai", Type: "openai"}})
			t.Cleanup(func() { modelRegistry.UnregisterClient(authID) })

			do := func(method, path, body, key string) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				if key != "" {
					req.Header.Set("Authorization", "Bearer "+key)
				}
				rr := httptest.NewRecorder()
				server.engine.ServeHTTP(rr, req)
				return rr
			}
			entry := func(path, listField, idField string) map[string]any {
				t.Helper()
				rr := do(http.MethodGet, path, "", "test-key")
				if rr.Code != http.StatusOK {
					t.Fatalf("GET %s status = %d body=%s", path, rr.Code, rr.Body.String())
				}
				var payload map[string]any
				if errUnmarshal := json.Unmarshal(rr.Body.Bytes(), &payload); errUnmarshal != nil {
					t.Fatalf("parse %s: %v", path, errUnmarshal)
				}
				items, _ := payload[listField].([]any)
				for _, item := range items {
					if m, _ := item.(map[string]any); m != nil && m[idField] == model {
						return m
					}
				}
				return nil
			}
			catalogEntry := func() map[string]any {
				t.Helper()
				return entry("/v1/models?client_version=0.180.0", "models", "slug")
			}

			before := catalogEntry()
			if before == nil {
				t.Fatal("model missing from the Codex catalog before the failure")
			}
			for _, field := range []string{"supported_reasoning_levels", "service_tiers"} {
				if list, _ := before[field].([]any); len(list) == 0 {
					t.Fatalf("baseline catalog entry has no %s: %#v", field, before[field])
				}
			}

			const requestBody = `{"model":"` + model + `","input":"hi"}`
			if rr := do(http.MethodPost, "/v1/responses", requestBody, "test-key"); rr.Code < 400 {
				t.Fatalf("failing upstream produced status %d", rr.Code)
			}
			calls := upstreamCalls.Load()
			if calls == 0 {
				t.Fatal("request never reached the synthetic upstream")
			}

			during := catalogEntry()
			if tc.wantInCatalog && !reflect.DeepEqual(during, before) {
				t.Errorf("Codex catalog entry during cooldown = %#v, want unchanged %#v", during, before)
			}
			if !tc.wantInCatalog && during != nil {
				t.Errorf("model listed in the Codex catalog after status %d", tc.status)
			}
			if entry("/v1/models", "data", "id") != nil {
				t.Error("cooling model listed by the plain OpenAI model list")
			}
			if rr := do(http.MethodGet, "/v1/models?client_version=0.180.0", "", ""); rr.Code != http.StatusUnauthorized {
				t.Errorf("unauthenticated catalog status = %d, want 401", rr.Code)
			}

			// Discovery must not reopen the route: the cooldown still rejects locally.
			if rr := do(http.MethodPost, "/v1/responses", requestBody, "test-key"); rr.Code < 400 {
				t.Errorf("request during cooldown status = %d, want an error", rr.Code)
			}
			if got := upstreamCalls.Load(); got != calls {
				t.Errorf("upstream calls during cooldown = %d, want %d", got, calls)
			}
		})
	}
}
