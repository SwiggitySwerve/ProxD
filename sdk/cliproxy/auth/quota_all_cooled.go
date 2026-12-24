package auth

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

// allCooledTrialGap is the minimum time between two all-cooled rechecks of the
// same credential, so a burst of client requests cannot hammer upstream.
const allCooledTrialGap = 60 * time.Second

// claudeTrialVerdict judges a 200 served on the cooled credential with the
// Claude adapter's own checks, against the windows that set its cooldown.
func claudeTrialVerdict(cooled *Auth, now time.Time) func(http.Header) QuotaVerdictState {
	windows, _ := claudeCooldownRejectedWindows(cooled, now)
	return func(headers http.Header) QuotaVerdictState {
		signals := make(map[string]string, len(headers))
		for key, values := range headers {
			if len(values) > 0 {
				signals[http.CanonicalHeaderKey(key)] = values[0]
			}
		}
		state, _ := claudeSignalsVerdict(signals, windows, now)
		return state
	}
}

// allCooledGate remembers when each credential was last rechecked because
// every candidate was cooled.
type allCooledGate struct {
	mu   sync.Mutex
	last map[string]time.Time
	// Only clear-mode trials can restore availability for another request.
	running   map[string]bool
	changed   chan struct{}
	completed atomic.Uint64
}

func (g *allCooledGate) lastCheck(id string) time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.last[id]
}

// claim books the gap and, for a clear-mode trial, publishes the pending
// check in the same critical section. A follower must never see a gap alone.
func (g *allCooledGate) claim(id string, now time.Time, round *allCooledRound) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if last, ok := g.last[id]; g.running[id] || (ok && now.Sub(last) < allCooledTrialGap) {
		return false
	}
	if g.last == nil {
		g.last = make(map[string]time.Time)
	}
	g.last[id] = now
	if round != nil {
		if g.running == nil {
			g.running = make(map[string]bool)
		}
		g.running[id] = true
		round.release = func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			delete(g.running, id)
			g.completed.Add(1)
			if g.changed != nil {
				close(g.changed)
				g.changed = nil
			}
		}
	}
	return true
}

// waitForTrial is only used after ordinary selection and all immediately
// available trials failed. Never wait for an excluded credential or a future
// timer probe. Wake on the first completion and run normal selection again.
func (g *allCooledGate) waitForTrial(ctx context.Context, round *allCooledRound, eligible []string, maxWait time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	g.mu.Lock()
	if g.completed.Load() != round.beforePick {
		// A trial finished between selection and subscribing to its result.
		g.mu.Unlock()
		return true
	}
	var changed <-chan struct{}
	for _, id := range eligible {
		if g.running[id] {
			if g.changed == nil {
				g.changed = make(chan struct{})
			}
			changed = g.changed
			break
		}
	}
	g.mu.Unlock()
	if changed == nil || maxWait <= 0 {
		return false
	}
	// This is a wait to acquire a credential. It never cancels the trial
	// or limits a dispatched request, and repeated wakes share one budget.
	if round.waitUntil.IsZero() {
		round.waitUntil = time.Now().Add(maxWait)
	}
	remaining := time.Until(round.waitUntil)
	if remaining <= 0 {
		return false
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return false
	case <-changed:
		return ctx.Err() == nil
	}
}

// allCooledRound is the per-request state of the recheck round that runs when
// selection fails because every candidate is cooled.
type allCooledRound struct {
	started bool
	probed  bool
	trials  int
	budget  int
	// requestRetry and retryRound say whether a retry round follows this one.
	requestRetry int
	retryRound   int
	// finalErr is the error the request returned before the round existed. It
	// is returned unchanged when no recheck succeeds.
	finalErr   error
	release    func()
	beforePick uint64
	waitUntil  time.Time
}

// Release before the next pick as well as on return. Two requests that tried
// different credentials must not end up waiting on one another.
func (r *allCooledRound) releaseTrial() {
	if r.release != nil {
		r.release()
		r.release = nil
	}
}

func newAllCooledRound(requestRetry, retryRound int) *allCooledRound {
	return &allCooledRound{budget: max(requestRetry, 0) + 1, requestRetry: requestRetry, retryRound: retryRound}
}

// errOr returns the error captured when the round started, or fallback when
// the round never started.
func (r *allCooledRound) errOr(fallback error) error {
	if r != nil && r.started {
		return r.finalErr
	}
	return fallback
}

// quotaTrial is one half-open trial in flight.
type quotaTrial struct {
	authID   string
	provider string
	policy   quotaRecheckPolicy
	identity quotaCooldownIdentity
	verdict  func(http.Header) QuotaVerdictState
	// Explicit verification runs before MarkResult. Any intervening change,
	// including a non-quota failure on another model, invalidates its clear.
	verificationGeneration *uint64
	// knownReset is the soonest reset of the cooldown before the trial, used to
	// book the trial in the recheck schedule when it clears.
	knownReset time.Time
}

func newQuotaTrial(auth *Auth, cfg *internalconfig.Config, now time.Time) *quotaTrial {
	key := quotaRecheckProviderKey(auth.Provider)
	return &quotaTrial{
		authID:     auth.ID,
		provider:   key,
		policy:     quotaRecheckPolicyFor(cfg, key),
		identity:   newQuotaCooldownIdentity(auth),
		verdict:    providerQuotaFor(key).trialVerdict(auth, now),
		knownReset: soonestKnownReset(auth, now),
	}
}

// verificationQuotaTrial uses the operator's pinned request as a recheck.
// It never sends a second request or broadens the set of routable models.
func (m *Manager) verificationQuotaTrial(auth *Auth, model string) *quotaTrial {
	now := m.quotaReconcile.schedule.now()
	provider := providerQuotaFor(auth.Provider)
	if provider.trialVerdict == nil || !claudeCredentialCooldownLive(auth, now) ||
		provider.rejects == nil || !provider.rejects(auth.Quota.cooldownSignals) {
		return nil
	}
	cfg := m.runtimeConfigSnapshot()
	if cfg == nil || cfg.Home.Enabled || quotaRecheckPolicyFor(cfg, auth.Provider).mode == internalconfig.QuotaReconcileOff {
		return nil
	}
	if !m.authSupportsRouteModel(registry.GetGlobalRegistry(), auth, model) {
		return nil
	}
	// The pinned request cannot vouch for an independent model cooldown.
	for _, state := range auth.ModelStates {
		if isModelStateActiveCooldown(state, now) {
			return nil
		}
	}
	trial := newQuotaTrial(auth, cfg, now)
	generation := auth.Generation
	trial.verificationGeneration = &generation
	return trial
}

// allCooledNext runs after selection failed with errPick. finalErr is what the
// request returns without a recheck. It returns a cooled credential to run a
// half-open trial on, reselect when an adapter recheck cleared a cooldown and
// selection should run again, or neither when the request should fail.
func (m *Manager) allCooledNext(ctx context.Context, round *allCooledRound, providers []string, model string, opts cliproxyexecutor.Options, tried map[string]struct{}, errPick, finalErr error) (trial *quotaTrial, auth *Auth, executor ProviderExecutor, provider string, reselect bool) {
	if m == nil || round == nil || m.HomeEnabled() {
		return nil, nil, nil, "", false
	}
	if !round.started {
		var cooldownErr *modelCooldownError
		if !errors.As(errPick, &cooldownErr) {
			return nil, nil, nil, "", false
		}
		cfg := m.runtimeConfigSnapshot()
		if cfg == nil || cfg.Home.Enabled || len(cfg.QuotaReconcile) == 0 {
			return nil, nil, nil, "", false
		}
		// A credential this request already tried that is still selectable (a
		// dropped connection does not cool it) and that a following retry round
		// will try again means the pool is not all cooled: the request's own
		// retry goes back to it, so no half-open trial is spent on the cooled
		// ones. A failure that cooled it, no retry round left, or a round that
		// ended in a 429 keeps the trial: after a 429 the next round usually
		// waits a quota floor first (a zero-hint transient 429 or disabled
		// cooling would not, and then the trial is merely redundant).
		if isRequestRetryRoundError(finalErr) && statusCodeFromError(finalErr) != http.StatusTooManyRequests && m.triedCredentialRetriedNextRound(ctx, round, providers, model, opts, tried) {
			return nil, nil, nil, "", false
		}
		round.started = true
		round.finalErr = finalErr
	}
	cfg := m.runtimeConfigSnapshot()
	if cfg == nil {
		return nil, nil, nil, "", false
	}
	gate := &m.quotaReconcile.allCooled
	candidates, eligible := m.allCooledCandidates(ctx, cfg, providers, model, opts, tried)

	if !round.probed {
		round.probed = true
		if m.allCooledAdapterRecheck(ctx, cfg, gate, candidates) {
			return nil, nil, nil, "", true
		}
	}

	halfOpen := make([]*Auth, 0, len(candidates))
	for _, candidate := range candidates {
		if providerQuotaFor(candidate.Provider).trialVerdict != nil {
			halfOpen = append(halfOpen, candidate)
		}
	}
	// Oldest last check first: a credential nothing has looked at for longest
	// is the likeliest to have reset.
	lastChecked := func(a *Auth) time.Time {
		last := gate.lastCheck(a.ID)
		if a.Quota.ObservedAt.After(last) {
			last = a.Quota.ObservedAt
		}
		return last
	}
	sort.SliceStable(halfOpen, func(i, j int) bool {
		li, lj := lastChecked(halfOpen[i]), lastChecked(halfOpen[j])
		if !li.Equal(lj) {
			return li.Before(lj)
		}
		return halfOpen[i].ID < halfOpen[j].ID
	})
	now := m.quotaReconcile.schedule.now()
	for _, candidate := range halfOpen {
		if round.trials >= round.budget {
			break
		}
		providerKey := executorKeyFromAuth(candidate)
		exec, ok := m.Executor(providerKey)
		var owner *allCooledRound
		if quotaRecheckPolicyFor(cfg, candidate.Provider).mode == internalconfig.QuotaReconcileClear {
			owner = round
		}
		if !ok || !gate.claim(candidate.ID, now, owner) {
			continue
		}
		round.trials++
		trial = newQuotaTrial(candidate, cfg, now)
		logEntryWithRequestID(ctx).WithFields(log.Fields{"provider": trial.provider, "auth_id": candidate.ID}).
			Info("quota recheck: every candidate is cooled, running a half-open trial on the user's request")
		return trial, m.indexedAuthCopy(candidate), exec, providerKey, false
	}
	_, _, maxWait := m.retrySettings()
	return nil, nil, nil, "", gate.waitForTrial(ctx, round, eligible, maxWait)
}

// allCooledAdapterRecheck synchronously rechecks cooled candidates whose
// provider has no half-open path but has a registered adapter. It reports
// whether any cooldown was cleared.
func (m *Manager) allCooledAdapterRecheck(ctx context.Context, cfg *internalconfig.Config, gate *allCooledGate, candidates []*Auth) bool {
	cleared := false
	for _, candidate := range candidates {
		key := quotaRecheckProviderKey(candidate.Provider)
		if providerQuotaFor(key).trialVerdict != nil {
			continue
		}
		adapter := m.quotaRecheckAdapter(key)
		if adapter == nil || !gate.claim(candidate.ID, m.quotaReconcile.schedule.now(), nil) {
			continue
		}
		if m.recheckQuotaCooldown(ctx, adapter, quotaRecheckPolicyFor(cfg, key).mode, candidate) {
			cleared = true
		}
	}
	return cleared
}

// triedCredentialRetriedNextRound reports whether tried holds a credential
// of one of providers that is selectable for model now and that a following
// retry round of this request will try again.
func (m *Manager) triedCredentialRetriedNextRound(ctx context.Context, round *allCooledRound, providers []string, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) bool {
	if len(tried) == 0 {
		return false
	}
	providerSet := make(map[string]struct{}, len(providers))
	for _, p := range providers {
		if norm := canonicalSchedulingProvider(p); norm != "" && norm != "mixed" {
			providerSet[norm] = struct{}{}
		}
	}
	now := time.Now()
	m.mu.RLock()
	defer m.mu.RUnlock()
	for id := range tried {
		auth := m.auths[id]
		if auth == nil || round.retryRound >= effectiveRequestRetryLimit(auth, round.requestRetry) {
			continue
		}
		if blocked, _, _ := isAuthBlockedForModelForRequest(ctx, auth, m.selectionModelForAuth(auth, model), now, opts.Headers); blocked {
			continue
		}
		if _, ok := providerSet[executorKeyFromAuth(auth)]; len(providerSet) > 0 && !ok {
			continue
		}
		return true
	}
	return false
}

// allCooledCandidates returns credentials to recheck and the IDs whose
// pending trials could unblock this request. A trial can already have cleared
// the manager's cooldown while its scheduler update is still in progress.
func (m *Manager) allCooledCandidates(ctx context.Context, cfg *internalconfig.Config, providers []string, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) (cooled []*Auth, eligible []string) {
	providerSet := make(map[string]struct{}, len(providers))
	for _, p := range providers {
		if norm := canonicalSchedulingProvider(p); norm != "" && norm != "mixed" {
			providerSet[norm] = struct{}{}
		}
	}
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	pinnedAuthID := pinnedAuthIDFromMetadata(opts.Metadata)
	registryRef := registry.GetGlobalRegistry()
	now := time.Now()

	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, candidate := range m.auths {
		if candidate == nil || candidate.Disabled || candidate.Status == StatusDisabled || candidate.RequiresSignIn {
			continue
		}
		mode := quotaRecheckPolicyFor(cfg, candidate.Provider).mode
		if mode == internalconfig.QuotaReconcileOff {
			continue
		}
		if _, used := tried[candidate.ID]; used {
			continue
		}
		if pinnedAuthID != "" && candidate.ID != pinnedAuthID {
			continue
		}
		providerKey := executorKeyFromAuth(candidate)
		if _, ok := providerSet[providerKey]; len(providerSet) > 0 && !ok {
			continue
		}
		if _, ok := m.executorLocked(providerKey); !ok {
			continue
		}
		if !eligibility.allows(candidate) {
			continue
		}
		if model != "" && !m.authSupportsRouteModel(registryRef, candidate, model) {
			continue
		}
		blocked, reason, _ := isAuthBlockedForModelForRequest(ctx, candidate, m.selectionModelForAuth(candidate, model), now, opts.Headers)
		if mode == internalconfig.QuotaReconcileClear && (!blocked || reason == blockReasonCooldown) {
			eligible = append(eligible, candidate.ID)
		}
		if blocked && reason == blockReasonCooldown && authHasQuotaCooldown(candidate) {
			cooled = append(cooled, candidate.Clone())
		}
	}
	return cooled, eligible
}

// indexedAuthCopy returns a copy of auth with its index assigned, as selection
// does for the credential it picks.
func (m *Manager) indexedAuthCopy(auth *Auth) *Auth {
	if auth.indexAssigned {
		return auth
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if current := m.auths[auth.ID]; current != nil {
		current.EnsureIndex()
		return current.Clone()
	}
	return auth
}

// finishQuotaTrial clears the trialled credential's cooldown when the
// served response says usage is allowed. The cooldown is cleared only if it is
// still the one observed before the trial.
func (m *Manager) finishQuotaTrial(ctx context.Context, trial *quotaTrial, headers http.Header) {
	if m == nil || trial == nil {
		return
	}
	state := trial.verdict(headers)
	source := "half-open-trial"
	if trial.verificationGeneration != nil {
		source = "credential-verification"
	}
	entry := logEntryWithRequestID(ctx).WithFields(log.Fields{
		"provider": trial.provider,
		"auth_id":  trial.authID,
		"verdict":  state.String(),
		"source":   source,
	})
	if state != QuotaVerdictAllowed {
		entry.Info("quota recheck: half-open trial served without an allowed status, cooldown kept")
		return
	}
	if trial.policy.mode != internalconfig.QuotaReconcileClear {
		entry.Info("quota recheck: half-open trial says usage is allowed, cooldown kept (observe mode)")
		return
	}
	_, _, errReset := m.resetQuota(ctx, trial.authID, func(current *Auth) bool {
		if trial.verificationGeneration != nil && current.Generation != *trial.verificationGeneration {
			return false
		}
		return !current.Disabled && current.Status != StatusDisabled && !current.RequiresSignIn &&
			newQuotaCooldownIdentity(current) == trial.identity
	})
	if errors.Is(errReset, errQuotaCooldownChanged) {
		entry.Info("quota recheck: cooldown changed during the half-open trial, keeping it")
		return
	}
	if errReset != nil {
		entry.Warnf("quota recheck: reset after half-open trial failed: %v", errReset)
		return
	}
	schedule := &m.quotaReconcile.schedule
	schedule.noteTrialCleared(trial.authID, schedule.now(), trial.policy, trial.knownReset)
	entry.Info("quota recheck: half-open trial says usage is allowed, cleared stale quota cooldown")
}

func quotaRecheckProviderKey(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}
