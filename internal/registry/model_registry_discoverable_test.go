package registry

import (
	"testing"
	"time"
)

func TestGetDiscoverableModels(t *testing.T) {
	const model = "synthetic-model"
	start := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	until := start.Add(time.Minute)
	transient := ClientModelProjection{ModelID: model, Suspended: true, SuspendReason: "upstream 520", SuspendUntil: until, TransientUpstream: true}
	forbidden := ClientModelProjection{ModelID: model, Suspended: true, SuspendReason: "forbidden", SuspendUntil: until}
	disabled := ClientModelProjection{ModelID: model, Suspended: true, SuspendReason: "disabled"}
	quota := ClientModelProjection{ModelID: model, Suspended: true, SuspendReason: "quota", SuspendUntil: until, QuotaExceeded: true}
	unbounded := ClientModelProjection{ModelID: model, Suspended: true, SuspendReason: "upstream 520", TransientUpstream: true}
	healthy := ClientModelProjection{ModelID: model}

	for _, tc := range []struct {
		name        string
		projections []ClientModelProjection
		mutate      func(*ModelRegistry)
		want        bool
		available   bool
	}{
		{name: "healthy", projections: []ClientModelProjection{healthy}, want: true, available: true},
		{name: "transient on the only route", projections: []ClientModelProjection{transient}, want: true},
		{name: "transient on every route", projections: []ClientModelProjection{transient, transient}, want: true},
		{name: "transient beside a disabled route", projections: []ClientModelProjection{transient, disabled}, want: true},
		{name: "transient beside a forbidden route", projections: []ClientModelProjection{transient, forbidden}, want: true},
		{name: "transient beside a quota cooldown", projections: []ClientModelProjection{transient, quota}, want: true},
		{name: "transient beside a healthy route", projections: []ClientModelProjection{transient, healthy}, want: true, available: true},
		{name: "disabled", projections: []ClientModelProjection{disabled}},
		{name: "forbidden", projections: []ClientModelProjection{forbidden}},
		{name: "forbidden beside a disabled route", projections: []ClientModelProjection{forbidden, disabled}},
		{name: "quota beside a disabled route", projections: []ClientModelProjection{quota, disabled}},
		{name: "transient without a deadline", projections: []ClientModelProjection{unbounded}},
		{
			name:        "manual suspension replaces the transient one",
			projections: []ClientModelProjection{transient},
			mutate:      func(r *ModelRegistry) { r.SuspendClientModel("a", model, "manual") },
		},
		{
			name:        "transient route removed, disabled route left",
			projections: []ClientModelProjection{transient, disabled},
			mutate:      func(r *ModelRegistry) { r.UnregisterClient("a") },
		},
		{
			name:        "last route removed",
			projections: []ClientModelProjection{transient},
			mutate:      func(r *ModelRegistry) { r.UnregisterClient("a") },
		},
		{
			name:        "model dropped from the route",
			projections: []ClientModelProjection{transient},
			mutate:      func(r *ModelRegistry) { r.RegisterClient("a", "codex", []*ModelInfo{{ID: "other"}}) },
		},
		{
			name:        "cause changes while reason and deadline stay the same",
			projections: []ClientModelProjection{transient},
			mutate: func(r *ModelRegistry) {
				changed := transient
				changed.TransientUpstream = false
				r.ApplyClientModelProjections("a", r.ClientRegistrationEpoch("a"), 2, []ClientModelProjection{changed})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTestModelRegistry()
			r.nowFunc = func() time.Time { return start }
			for i, projection := range tc.projections {
				client := string(rune('a' + i))
				r.RegisterClient(client, "codex", []*ModelInfo{{ID: model}})
				if !r.ApplyClientModelProjections(client, r.ClientRegistrationEpoch(client), 1, []ClientModelProjection{projection}) {
					t.Fatal("projection rejected")
				}
			}
			// Read once first, so a stale snapshot would show up after mutate.
			r.GetAvailableModels("openai")
			r.GetDiscoverableModels("openai")
			if tc.mutate != nil {
				tc.mutate(r)
			}
			if got := listedIDs(r.GetDiscoverableModels("openai"))[model]; got != tc.want {
				t.Errorf("discoverable = %v, want %v", got, tc.want)
			}
			if got := listedIDs(r.GetAvailableModels("openai"))[model]; got != tc.available {
				t.Errorf("available = %v, want %v", got, tc.available)
			}
		})
	}
}

func TestGetDiscoverableModelsAfterTransientDeadline(t *testing.T) {
	const model = "synthetic-model"
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	until := now.Add(time.Minute)
	r := newTestModelRegistry()
	r.nowFunc = func() time.Time { return now }
	r.RegisterClient("a", "codex", []*ModelInfo{{ID: model}})
	epoch := r.ClientRegistrationEpoch("a")
	r.ApplyClientModelProjections("a", epoch, 1, []ClientModelProjection{
		{ModelID: model, Suspended: true, SuspendReason: "upstream 520", SuspendUntil: until, TransientUpstream: true},
	})
	if r.GetModelCount(model) != 0 || !r.IsModelSuspendedForClient("a", model) {
		t.Fatal("transient cooldown no longer suspends the client")
	}

	now = until
	if !listedIDs(r.GetDiscoverableModels("openai"))[model] || !listedIDs(r.GetAvailableModels("openai"))[model] {
		t.Fatal("model not listed after its cooldown expired")
	}
	r.CleanupExpiredQuotas()

	// A later non-transient suspension must not inherit the old cause.
	r.ApplyClientModelProjections("a", epoch, 2, []ClientModelProjection{
		{ModelID: model, Suspended: true, SuspendReason: "forbidden", SuspendUntil: until.Add(time.Hour)},
	})
	if listedIDs(r.GetDiscoverableModels("openai"))[model] {
		t.Fatal("forbidden model is discoverable after an earlier transient cooldown")
	}
}

func TestGetDiscoverableModelsOrdersEqualPriorityModelsByID(t *testing.T) {
	r := newTestModelRegistry()
	r.RegisterClient("a", "codex", []*ModelInfo{{ID: "zulu"}, {ID: "bravo"}, {ID: "alpha"}})
	for range 10 {
		got := r.GetDiscoverableModels("openai")
		if len(got) != 3 || got[0]["id"] != "alpha" || got[1]["id"] != "bravo" || got[2]["id"] != "zulu" {
			t.Fatalf("expected stable model ID ordering, got %v", got)
		}
	}
}
