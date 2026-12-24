# Local patch: ultrafast account gate

Base: upstream `v8.0.80` (`f5c5681a`). Branch: `main`, ProxD's only branch: PRs target it and
hub images are built from it. Until 2026-11-21 that branch was `local/ultrafast-v8.0.65`, a name
kept from the release it started from; it was merged into `main` and retired (older notes below
still name it).

Upstream `v8.0.76` was merged in on 2026-11-17 and `v8.0.80` on 2026-11-21, each with a
merge commit, so the fork's commits keep their SHAs. See "Upstream v8.0.76 merge" and
"Upstream v8.0.80 merge" below for what was adapted.

Rebased from `v8.0.44` on 2026-11-11. Upstream replaced `tidwall/gjson`/`sjson`
with `MoeForge/moego/ojson` and rewrote the Codex executors and usage parsers on
`ojson.Doc`; the patches now use `ojson` and sit beside upstream's new hosted
image-generation check (the tier guard runs right after it).

This is a deployment-specific policy patch, not an upstream feature. Upstream
already forwards the `ultrafast` service tier (#5924). This patch only decides
which credential may serve it.

## Behavior

- Requests with `service_tier=ultrafast` may only be served by a `codex`
  credential listed under `routing.ultrafast` in config
  (`sdk/cliproxy/auth/service_tier_account.go`). A credential matches when its
  Codex `account_id` (auth file metadata) is in `account-ids`, its credential id
  (the auth file name) is in `auth-ids`, or its `email` metadata is in `emails`.
  Prefer `account-ids`; `emails` is a fallback and is used only when listed.
- **Unset means denied.** If `routing.ultrafast` is missing or every list is empty,
  ultrafast is denied for every credential (fail closed). The operator must set the
  key before rolling out a build with this change, or ultrafast stops working.
- Every other tier is unchanged.
- Selection skips ineligible credentials (`authSelectionEligibility.allows`).
- A final-payload and routing-hint guard (`helps.ValidateCodexServiceTier`,
  `executor.CodexRoutingHintHeader`) runs in the codex execute, stream, images
  and websocket executors, so a rewritten or toggled tier cannot reach a
  different account.
- Violations return a request-scoped 403. The credential is not marked failed
  and the request is never retried on another account.

## Known consequence

If the ultrafast account is cooled down or unavailable, ultrafast has no
eligible credential and fails with 403/503 instead of falling back. This is
intentional (fail closed). A stale `usage_limit_reached` cooldown therefore
turns into a hard ultrafast outage until it is cleared with
`POST /v8/management/routing/cooldown/reset` (body `{"auth_index": "..."}`) or a restart.

## Changing the account

The entitlement lives in config, not in source; no rebuild is needed to move it.
Edit `routing.ultrafast` in `config.yaml` (applied on config reload; the policy is replaced
on every reload, so removing an entry revokes it immediately):

    routing:
      ultrafast:
        account-ids: ["<codex-account-id>"]

The value for `account-ids` is the `account_id` field in the target Codex auth
file. Read it from the auth file itself, or from the credential listing, and do
not paste it into commits, issues or PR text.

## Verification (v8.0.65, golang:1.26-bookworm)

    gofmt -l <changed files>   # clean
    go build ./...
    go vet ./sdk/cliproxy/auth/... ./sdk/cliproxy/executor/... ./internal/runtime/executor/...
    go test -count=1 ./sdk/cliproxy/auth/... ./sdk/cliproxy/executor/... ./internal/runtime/executor/...

## Upstream request compression (v8.0.44)

v8.0.44 can zstd-compress Codex request bodies and retries once uncompressed when
upstream rejects them. Each executor builds headers through `prepareHeaders`, and
the guard runs right after it on the plaintext JSON that `cacheHelper` returns,
never on the compressed wire bytes. The retry reuses the same body and the same
`prepareHeaders`, so it cannot carry a tier the guard did not see.
`TestUltrafastGuardRejectsCompressedRequestBeforeUpstream` covers this; removing
the guard makes it fail.

## Claude Code startup probe

Claude Code sends `HEAD /api/hello` to `ANTHROPIC_BASE_URL` each time it starts.
Upstream answers 404 and writes an error log for each probe. `server_routes.go`
answers it with the `/healthz` handler (HEAD only; GET stays unrouted).
Test: `TestClaudeCodeHelloProbe`.

## Related upstream work

- PR #6740 adds `helps/codex_service_tier.go` and downgrades ultrafast for
  non-`promax` plans. The guard files here are named `codex_ultrafast_guard*.go`
  to avoid colliding with it.

## Quota reconciler

Not local-only: proposed upstream as router-for-me/CLIProxyAPI#6997. It is opt-in.
Set `routing.cooldown.quota-reconcile: true` in config.yaml (this deployment does).
`sdk/cliproxy/auth/quota_reconcile.go`: every 30 seconds, and right after a request
is rejected by a cooldown, each Codex credential holding a quota cooldown is checked
against `/backend-api/wham/usage`. It is cleared through `Manager.ResetQuota` only
when `rate_limit.allowed` is true and `limit_reached` is false. Failed, non-200 or
incomplete probes keep the cooldown. Disabled credentials are never probed.
Providers plug in through `QuotaRecheckAdapter` (`quota_recheck.go`, registered per
provider with `Manager.RegisterQuotaRecheckAdapter`; `NewManager` registers the Codex, Claude and
Antigravity adapters from the provider registry, `provider_registry.go`). A cooldown is
cleared only if it is still the one the probe observed (recover time, credential
version and epoch unchanged), so a newer cooldown set mid-probe survives.
Tests: `quota_reconcile_test.go`, `quota_recheck_test.go`.

`quota-reconcile` takes the old bool (`true` is `codex: clear`, `false` is off) or a
per-provider map, for example
`{codex: {mode: clear}, claude: {mode: observe, interval: 30m, near-reset-interval: 5m, near-reset-window: 1h}}`.
`mode` is `off`, `observe` (log the verdict with provider, credential id, verdict and
signals; never clear) or `clear`. Each cooled credential has its own next-check time:
`interval` normally, `near-reset-interval` within `near-reset-window` before its soonest
known reset. Codex defaults reproduce the original loop (every pass, at least 10s
apart, no near window); other providers default to 30m, 5m and 1h, and no interval
goes below 10s. If a credential the loop cleared gets a quota 429 within 10 minutes,
its interval doubles (cap 6h) until its known reset passes. The loop stays idle in
Home mode, and `service_lifecycle.go` still only starts it outside Home mode.
Config: `internal/config/quota_reconcile.go`. Cadence and backoff:
`quota_recheck_schedule.go`. Tests: `quota_recheck_modes_test.go`,
`internal/config/quota_reconcile_test.go`.

The Codex probe URL follows the credential's `base-url` when one is set (a trailing
`/codex` is dropped, so `https://chatgpt.com/backend-api/codex` still maps to
`.../backend-api/wham/usage`); without one it is the chatgpt.com default.

### Claude adapter

`quota_recheck_claude.go`, registered for `claude`. It only rechecks cooldowns set
by a unified rate-limit rejection (credential-scoped `credential_quota`, or a model
state carrying rejected unified windows); ordinary model-level 429s keep their own
short backoff.

- Verdict: one minimal real inference through `Manager.VerifyInference` (16 output
  tokens) on the cheapest registered model (haiku, then sonnet, then the rest). Under
  model-level cooling it skips models that have their own cooldown, because a success
  clears that model through `MarkResult`. Allowed needs a 200 whose
  `Anthropic-Ratelimit-Unified-Status` is `allowed` or `allowed_warning`, no window
  `rejected`, and every window that set the cooldown reported as allowed. One exception
  covers a plan upgrade that removes the five-hour limit. When every `5h-*` field has
  disappeared, the response must name `seven_day` as its representative claim, allow
  the weekly window, report utilization below 1 and give the same valid future reset
  for both the weekly window and the unified claim. A response served on overage,
  partial five-hour data or any other missing blocking window keeps the cooldown.
  Disabled overage alone does not reject a weekly allowance. The 200 does
  not have to finish: Haiku thinks first, so its reply is always cut off at the 16
  tokens and `VerifyInference` reports `incomplete_response`. For those replies
  `VerifyInference` stores the rate-limit headers itself
  (`observeIncompleteResponseQuota`, since `MarkResult` is not called) and the verdict
  judges them. Before this, no Claude probe could answer allowed. A 429 or a
  rejected status is limited; `MarkResult` inside `VerifyInference` re-derives the
  deadline once and the loop adds nothing. Everything else is unknown and keeps the
  cooldown. A clear goes through the same guarded `resetQuota` as Codex.
- An operator can also use `POST /v8/management/credentials/verify` with a registered
  model while another credential is healthy. A completed verification in `clear` mode
  checks the same response headers and can release a credential-wide unified rejection
  without a second request. An independent model cooldown, an intervening change to the
  credential or an incomplete verification prevents this clear. Choose a model that can
  finish the verification in 16 tokens. Scheduled probes retain their own verdict and can
  still judge a token-budget cutoff as described above.
- Usage snapshot (advisory, never clears): `GET /api/oauth/usage` with
  `anthropic-beta: oauth-2025-04-20` through the executor, at most every 10 minutes
  per cooled OAuth credential. A moved reset time (more than 1 minute), a dropped
  percentage, a changed limit severity or `is_active`, or toggled extra usage or spend
  requests an early verdict, at least 2 minutes after the previous one. A failed
  snapshot (including the endpoint's occasional 429) keeps the baseline and doubles
  the snapshot interval, capped at 1 hour.
- In `observe` mode verdicts are logged at info, including unknown ones with their
  reason. Claude is only rechecked when `quota-reconcile` lists it; the legacy `true`
  still means Codex only.

Tests: `quota_recheck_claude_test.go`.

### Antigravity adapter

`quota_recheck_antigravity.go`, registered for `antigravity` at the slow default cadence. A
429 stores the reset Google named then, but an upgrade (Google AI Ultra Lite to Ultra) starts
fresh windows at once; before this adapter the hub kept the stale cooldown until the old reset.

- Verdict: `POST /v1internal:retrieveUserQuotaSummary` with the credential's `project_id`,
  through the executor. The summary groups models by family ("Gemini Models", "Claude and GPT
  models"), each group with weekly and five-hour buckets. Each cooled model maps to its group
  by id prefix (`gemini-`, `claude-`, `gpt-`); a `credential_quota` cooldown, or one no model
  state explains, needs every group. Allowed needs `remainingFraction` above 0 in every bucket of
  every needed group; a missing fraction counts as spent (the summary omits zeros). A spent
  bucket is limited. A cooled model with no known family, a missing group, an empty summary or
  any non-200 keeps the cooldown. A clear goes through the same guarded `resetQuota`.
- Usage snapshot: the stored observation, no upstream call (as Codex).
- When every candidate is cooled (always, on a one-credential Gemini instance), the all-cooled
  round below runs this verdict on the next request, so a reset or upgrade is picked up by that
  request (at most once per 60s per credential).
- Enable with `quota-reconcile: {antigravity: {mode: clear}}` on the Gemini instance.

Tests: `quota_recheck_antigravity_test.go`.

### All-cooled recheck round

When every candidate for a request is cooled, the request runs one recheck round before
it returns the cooldown 429 (`quota_all_cooled.go`, hooked into `executeMixedOnce` and
`executeStreamMixedOnce` where selection fails). It only applies to credentials holding a
quota cooldown whose provider mode is not `off`, never runs while an uncooled candidate
exists, bypasses the per-credential schedule above, and skips Home mode. Providers whose
registry entry has a `trialVerdict` (Claude) get a half-open trial: the user's own request is sent
on the cooled credential with the oldest last check, then the next, up to
`request-retry + 1` trials. The client receives a successful trial response. In `clear`
mode, the same header checks as the Claude adapter above must pass before the hub
clears the observed cooldown. A newer rejection wins. In `observe` mode the cooldown
stays in place. A 429 goes through
`MarkResult` as usual. Other providers with a registered adapter (Codex) get a synchronous
`Verdict` per cooled credential and then selection runs again. Each credential is rechecked
at most once per 60s. If no immediate choice remains, selection can wait for another
request's half-open trial of an eligible credential in `clear` mode. Cancellation or
`max-retry-interval` ends the wait for that round. Each caller runs its own selection
and inference. A non-streaming trial stays in progress until its reply arrives, even
past the 60s gap. A failed trial leaves the original cooldown error intact. Selection
does not wait on manual verification or scheduled probes. Token counting is not covered.
Tests: `quota_all_cooled_test.go`. Staging covers the trial gap in
`deploy/local/staging/scenarios/all-cooled-one-lifts.sh` and same-session failover and
immediate reuse after a plan change in `deploy/local/staging/scenarios/claude-five-hour-upgrade.sh`.

## Quota recheck probe deadlines

Named exception to the AGENTS.md rule that forbids timeouts once an upstream connection
exists: the quota recheck probe deadlines in `sdk/cliproxy/auth/quota_reconcile.go`
(`quotaProbeTimeout`, 20s, wraps each adapter `Verdict` and each `UsageSnapshot`; for
Claude the verdict is a 16-token inference request, which also runs under it). The probe is a background
check, not a user request, and a hung probe would stall the loop for every other
credential. AGENTS.md cannot change in a PR here (a workflow auto-closes such PRs),
so the exception is recorded here and in the PR body.

## Soonest-reset routing

Local only. Set `routing.strategy: soonest-reset` (also `soonestreset`, `sr`).
It works bare and as the `routing.session-affinity` fallback.
`sdk/cliproxy/auth/selector_soonest_reset.go` takes the same candidates as fill-first
(availability, highest priority tier, Codex websocket preference) and picks the
credential whose longest quota window resets soonest, so quota that is about to
expire is spent first. Lowest rank wins; ties keep ID order:

1. No current observation: tried first. That is never observed since start
   (`Quota.ObservedAt` zero; with `save-cooldown-status: true` a restored observation
   counts as observed), observed longer ago than the staleness threshold, or the
   observed reset has passed. A response without quota headers leaves the old snapshot
   in place, so such a credential keeps this rank on every pick until a response with
   headers arrives (meanwhile the strategy keeps choosing it, like fill-first).
2. Known future reset: soonest first.
3. Observed recently but no usable reset time: last.

Staleness: an observation older than `soonestResetStaleAfter` (6h) is Unknown and
ranks in the refresh bucket, whatever its reset time or signals say, so an idle
credential gets traffic and a new observation instead of ranking on an old snapshot.
6h is just over the 5h Claude window: an older snapshot has outlived a whole short
window. Without `save-cooldown-status` observations are in memory only, so after a
restart every credential is unobserved; a restored one is still judged by its age. The check uses the same `now` the pick uses.

Reset time comes from a per-provider function, the `resetWindow` of the credential's
provider in the provider registry (`provider_registry.go`). Each function names its windows and returns the reset time
to rank on plus the window name:

- Claude (`Anthropic-Ratelimit-Unified-<window>-Reset`, epoch seconds), first usable
  of: `7d_oi` (only for Fable models), `7d`, `unified`. `5h` is named but never ranked
  on. The `7d_oi` window is model-scoped, so it never ranks a model outside its scope;
  the model test is `claudeModelHas7dOIWindow` (the executor tells `7d_oi` apart only
  by response headers, so there was no existing model check to reuse). Whether the
  Fable window really is `7d_oi` is a measure-first item in the roadmap.
- Codex: `secondary`, else `primary`, using `X-Codex-<Window>-Reset-At`, else
  `X-Codex-<Window>-Reset-After-Seconds` added to `ObservedAt` (zero means the window
  just reset).
- Other providers have no entry, so no reset time, and fall back to fill-first order.
It only reads the quota headers the hub already stores after each response. It makes
no extra upstream calls and keeps no state.
Tests: `selector_soonest_reset_test.go`, `service_config_soonest_reset_test.go`,
`config_basic_soonest_reset_test.go`.

## Persisted quota observations

Active only with `routing.cooldown.save-cooldown-status: true` and never under Home
(the cooldown store is nil there). Each `.cds` record may carry an `observation`
object: `signals` (quota headers only, re-filtered through
`isQuotaSignalHeaderForProvider` on write and on restore), `observed_at` and
`source` (`response_headers`). A credential or model that is not cooling gets an
observation-only record with `status: observed` and a zero `next_retry_after`.
Restore sets only `Quota.Signals`/`ObservedAt` (newest wins) and never creates,
extends or shortens a cooldown. Saves caused only by an observation change are
throttled to one per 30s; cooldown saves carry the latest observations, and
shutdown flushes pending ones. A crash loses at most the observations since the
last save. Older builds ignore the `observation` field and the observation-only
records (their `next_retry_after` is zero) and drop them on their next save.
Code: `sdk/cliproxy/auth/quota_observation_state.go`; tests:
`quota_observation_state_test.go`.

## Provider registry (3.2) — inventory and plan

Roadmap 3.2 replaces provider-name switches with a registry, one decision group per
slice, each behind characterization tests written and run green on the unchanged code.

Inventory (base `local/ultrafast-v8.0.65` at 8ada42e7): a grep for `case`/`==`/`!=`/`EqualFold` on
provider string literals in `sdk/` and `internal/`, excluding `internal/translator/`
and `internal/runtime/executor/`, gives 204 lines in 75 functions across 43 files,
plus three provider-keyed maps. Grouped by the decision they make:

1. **Quota observation and recheck (slice 1, done).** Now one `providerQuota` entry
   per provider in `sdk/cliproxy/auth/provider_registry.go`:
   - `quota_signals.go:20` `ProviderSupportsQuotaObservation` (claude, codex, devin);
     its callers are unchanged: `quota_signals.go:42`, `cooldown_evidence_log.go:36`,
     `quota_observation_state.go:92`, `internal/api/handlers/management/auth_files.go:898,918`.
   - `selector_soonest_reset.go:60` `soonestResetWindows` (claude, codex).
   - `quota_all_cooled.go:28` `allCooledTrialVerdicts` (claude), read at :151, :185, :202.
   - `conductor.go:290-291` default `QuotaRecheckAdapter`s registered by `NewManager`.
   Tests: `provider_quota_characterization_test.go`.
2. **Quota-signal parsing into named windows (slice 2, done; 2b done in slice 4).** The
   `providerQuota` entry gained three fields (`provider_registry.go:16-25`):
   - `signalRank`: the per-provider header allowlist and retention rank, formerly
     `isQuotaSignalHeaderForProvider` and `quotaSignalRetentionRank`. Now
     `quota_signals.go:181` `claudeSignalRank` and `:186` `codexSignalRank` (+ `:214`
     `hasCodexLimitMarker`), read by `collectQuotaSignals` at `:118`.
   - `rejects`: Claude's `hasRejectedClaudeUnifiedSignals`, read by
     `rejectedClaudeSignalsForCooldown` at `quota_signals.go:92`.
     `sanitizePersistedClaudeCooldownSignals` (`:104`) keeps its Claude-only
     unified-prefix filter and reaches the rule through that function. Both keep
     their names, so their `conductor_cooldown.go` call sites are untouched.
   - `recheckCadence`: Codex's probe-every-pass default, read by
     `quotaRecheckPolicyFor` at `quota_recheck_schedule.go:61`. Providers without
     one keep the slow `claudeRecheck*` defaults (`:20-22`).
   Tests: the `SignalAllowlist`, `SignalRetentionOrder`, `SignalRankOrder` (the rank of
   each header class per provider), `RejectedCooldownSignals` and `RecheckCadence` cases
   in `provider_quota_characterization_test.go`.

   **Slice 2b (done in slice 4): legacy `quota-reconcile: true` = codex clear.**
   `internal/config/quota_reconcile.go` `QuotaReconcileFromBool` (parse) and
   `MarshalYAML` (save back as `true`) now ask `providerspec.LegacyQuotaReconcileProvider()`.
   The import cycle (`sdk/cliproxy/auth` imports `internal/config`) is broken by the
   leaf package `internal/providerspec`, which imports nothing from this module.
   Tests: `quota_reconcile_legacy_characterization_test.go`.
3. **429 classification and cooldown scope (slice 3, done).** Whether a provider's
   rejection signals pin its cooldowns, are restored on restart and are echoed on the
   429 the hub returns is now `providerPinsCooldownSignals` (`provider_registry.go`),
   true when the entry has a `rejects` rule (Claude only). It replaced the `"claude"`
   literals in `selector.go` `newModelCooldownErrorWithCause` (was
   `isClaudeCooldownProvider`) and `claudeUnifiedCooldownForAuth`, `scheduler.go`
   `claudeCooldownSummaryLocked`, and both signal restores in `conductor_cooldown.go`
   `restoreCooldownRecordLocked`. The unified-rejection capture already went through
   the registry (`rejectedClaudeSignalsForCooldown`, slice 2).
   The signal *format* stays Claude's: `hasRejectedClaudeUnifiedSignals`, the
   unified-prefix filter in `sanitizePersistedClaudeCooldownSignals` and
   `appendClaudeUnifiedHeaders` read and write Anthropic header names. They become
   per-provider only when a second provider gets a `rejects` rule.
   Reclassified from this group: `conductor_cooldown.go` `providerCoolingOverrideForAuth`
   has no provider literal (it reads the OpenAI-compatible config);
   `conductor_request_scoped_errors.go` maps a provider to its config key section
   (group 7); `isTerminalRefreshError`'s Codex `invalid_grant` rule
   (`conductor_cooldown.go`) is refresh behaviour (slice 4).
   Tests: `CooldownSignalGates` in `provider_quota_characterization_test.go`.
4. **Authenticator, login and refresh (slice 4, done).** The exported part of the
   registry is `internal/providerspec` (`Spec` per provider, `For`, `OAuthFlow`,
   `LegacyQuotaReconcileProvider`): static facts only, no imports from this module, so
   management handlers, `internal/config` and `sdk/cliproxy/auth` can all read it. Moved:
   - `DefaultRefreshLead` (Codex 96h): `types.go` `ProviderRefreshLead` and the
     `CodexOuterNeedsRefresh` fallback, both through `providerDefaultRefreshLead`.
     `auth.CodexOuterRefreshLead` stays exported and equals the registry value.
   - `InvalidGrantIsTerminal` (Codex): `conductor_cooldown.go` `isTerminalRefreshError`.
   - `OAuthFlow`/`OAuthAliases`: `oauth_sessions.go` `NormalizeOAuthProvider`.
   - `IdentitylessLogin` (kimi, kimi-ai): `auth_files_provider_oauth.go`
     `isIdentitylessOAuthProvider`.
   - `LegacyQuotaReconcile` (Codex): slice 2b above.
   Tests: `provider_refresh_characterization_test.go` (auth),
   `provider_login_characterization_test.go` (management) and the 2b test.
   Left as switches, with the reason:
   - `auth_files_v8.go` `StartOAuthV8` and `ImportOAuthV8`: dispatch to `Handler`
     methods, a method table rather than a provider fact; the Kimi domain choice
     (`normalizeOAuthProviderWithDomain`, `resolveTargetOAuthProvider`) reads Kimi's own
     domain helpers. `oauth_siwc.go`: SIWC is a Codex-only flow by definition.
   - `internal/watcher/synthesizer/file.go` (gemini to gemini-cli rename, Kimi domain,
     Codex `plan_type` from the id_token, Vertex) and `sdk/auth/filestore.go:254`
     (gemini skip): auth-file format parsing, each tied to that provider's file shape.
   - `sdk/cliproxy/service_auth.go` websocket teardown on removal: executor wiring
     (group 6).
5. **Model catalog source (slice 5, done; 5b done).** `internal/providerspec` `Spec`
   gained three fields:
   - `ModelCatalog` and `ModelCatalogAliases`, read through `providerspec.ModelCatalog`:
     which built-in static catalog a provider name or alias reads (`gemini-interactions`
     reads `gemini`; `kimi-ai`, `kimi.ai`, `kimi.com` read `kimi`; `x-ai` and `grok` read
     `xai`, but `x.ai` reads none; `muse` reads `meta`). `internal/registry`
     `GetStaticModelDefinitionsByChannel` now switches on the catalog name only, mapping
     each catalog to its model getter; `LookupStaticModelInfoByChannel` and the
     management static-definitions handler reach it through that function.
   - `NoOAuthModelAlias` (gemini): `oauth_model_alias.go` `OAuthModelAliasChannel`, whose
     switch returned the provider name for every other provider.
   Tests: `internal/registry/provider_catalog_characterization_test.go` and
   `sdk/cliproxy/auth/provider_catalog_characterization_test.go`.
   Left as switches, with the reason:
   - `sdk/cliproxy/service_models.go` `registerModelsForAuthWithConfigAndCache`: each case
     binds the provider's own config section (group 7: `resolveConfigXKeyForConfig`,
     `buildXConfigModels`), the Codex plan-type catalog and the Antigravity remote
     catalog path, so it is a method table. Its names differ from the static catalog
     (`x-ai`, `grok`, `muse` fall through to OpenAI compatibility there), so it does not
     read `ModelCatalog`. The `openai-compatibility` default branch is config (group 7).
   - `sdk/cliproxy/auth/conductor_models.go` `configuredModelAliasEntries` and the
     upstream-model switch, and `api_key_model_capabilities.go` the configured
     capability switch: config key sections (group 7).
   - `sdk/cliproxy/antigravity_models.go`: Antigravity's own remote catalog, provider-only
     by definition (like SIWC in slice 4).
   - `internal/registry/model_registry.go` model formatting by `"claude"`/`"gemini"`:
     handler formats, not credential providers (group 8).
   - `internal/client/codex/models/models.go` Devin detection: classifies a model by its
     `type`, `owned_by` and id prefix (group 8), with one provider check (slice 5b).
   **Slice 5b (done).** `Spec` gained two more fields:
   - `ResponsesWebSearch` (`Supported`, `Unsupported`, unknown), read through
     `providerspec.ResponsesWebSearch`: whether a provider's Responses path supports native
     web search. `internal/registry` `responsesWebSearchProviderPathSupport` now only turns
     the answer into its `*bool`. Supported: codex, xai, claude, antigravity. Unsupported:
     gemini, gemini-interactions, interactions, aistudio, vertex, kimi, kimi-ai, openai,
     openai-compatibility, every `openai-compatible-*` name, and `kimi.ai`/`kimi.com`, which
     get their own entries with only this field so their login and catalog facts stay
     with `kimi`. Other aliases (`x-ai`, `grok`, `anthropic`, `cognition`, ...) stay unknown.
   - `ModelType` (devin): the model `type` that marks models the provider serves.
     `internal/api/server_routes.go` `formatHomeCodexModel` tags a Home model with it, and
     `internal/client/codex/models/models.go` `isCodexClientDevinModel` treats a model
     served by a provider whose `ModelType` is `devin` as a Devin model. `cognition` is an
     OAuth alias only and still does not mark a model. `formatHomeCodexModel` now trims the
     provider name before the lookup; its only caller passes names `decodeHomeModels`
     already trimmed and lower-cased, so the output is unchanged.
   Tests: `internal/registry/provider_websearch_characterization_test.go`,
   `internal/api/provider_home_codex_characterization_test.go` and
   `internal/client/codex/models/provider_devin_characterization_test.go`.
   Left as a switch, with the reason: `formatHomeCodexModelWithSettings` sorting `codex`
   first. Codex's oauth-settings win there because the list is served to the Codex client,
   so the rule belongs to that endpoint, not to the Codex provider; a registry field would
   name a call site. Pinned by `CodexSettingsFirst` in the Home Codex test.
6. **Executor and transport wiring (decided: one fact moved, the rest stays as code).**
   Moved: `PrefersWebsocket` (codex, xai) in `internal/providerspec`, read by
   `scheduler.go` `providerPrefersWebsocketTransport`, which the scheduler and the
   weighted selector both call. Test: `provider_transport_characterization_test.go`.
   Left as code, with the reason:
   - `selector.go` `preferCodexWebsocketAuths` still names `codex`. The round-robin,
     fill-first and soonest-reset selectors' own `Pick` (the legacy path) apply the
     preference to Codex only, while the scheduler and the weighted selector also apply
     it to xai. That difference is upstream's; reading the field there would change
     which xai credential those selectors pick.
   - `conductor_selection.go` `pickNext` (`targetKey == "codex"`) is the SIWC
     request-aware selection check, a Codex-only flow, not a transport preference.
   - `sdk/api/handlers/openai/openai_responses_websocket.go` and
     `openai_responses_websocket_session.go` test the same two providers (codex, xai)
     to choose the upstream websocket path. They could read the field. Both files are
     unchanged from upstream, and four edits there would be fork differences to carry
     through every upstream merge; move them if a third websocket provider appears.
   - `sdk/cliproxy/service_executors.go` (which executor to register) and
     `conductor_execution.go` (provider to translator format) pick concrete functions
     and formats. A registry entry for them would be a table of functions under
     another name.
   - Local name-mapping rules with one owner, not facts other packages share:
     `selector.go` `canonicalLCPProvider` folds provider names into session-affinity
     namespaces; `sdk/cliproxy/usage/accounting.go` `tokenAccountingSemanticsFor`
     classifies token-count semantics from provider and executor names;
     `sdk/cliproxy/service_plugins.go` expands a Kimi name to all its aliases for a
     refresh; `openai_images_handlers.go` and `openai_videos_handlers.go` recognise the
     xai vendor prefixes of a model name.
7. **Config key sections (not planned).** These map a provider to its own config list
   (`claude-api-key`, `codex-api-key`, ...): `types.go:707-717`,
   `internal/api/handlers/management/config_auth_index.go:454-617`, `api_tools.go:946-962`,
   `internal/config/config_v8.go:410,490`, `weight.go:47`, `config_yaml.go:918,924`,
   `internal/watcher/synthesizer/config.go:328,331`, `internal/util/provider.go:20`.
8. **Out of scope.** `internal/thinking/` (`apply.go`, `strip.go`, `summary.go`,
   `validate.go`, `configuration_update.go`) switches on translator formats inside the
   canonical-to-provider thinking pipeline, not on credential providers.
   `internal/signature/provider_compatibility.go`, `internal/cache/signature_cache.go`,
   `internal/pluginhost/adapters.go:93` and `internal/auth/kimi/kimi.go:71` classify
   model families or domains.

Slice order: 1, 2, 3, 4, 5, 5b, 6. All are done; nothing remains in roadmap 3.2.
Slices 1-3 extend the unexported `providerQuota` entry in `sdk/cliproxy/auth` (behaviour
that needs auth types); slices 4, 5, 5b and 6 add static facts to the exported
`internal/providerspec`, which `internal/registry` can also import.

## Management key failures count distinct keys

`AuthenticateManagementKey` (`internal/api/handlers/management/handler.go`) bans a client
address for 30 minutes after 5 failed management-key attempts. Upstream counts every
attempt. Here each distinct wrong key (a SHA-256 of it, never the key) counts once per
address until the next success or ban, and a missing key counts as one more key.

Why: rootless podman delivers every host-side caller (the dashboard, a browser through it,
local scripts, and LAN or tailnet clients through the published port) from the same
address, `10.0.2.100`. On 2026-11-12 one page firing nine requests with a stale key banned
that address, which locked every management client out of the hub for 30 minutes.
Trusting that address instead would turn off brute-force protection for everyone, because
remote callers arrive as the same address. Guessing still needs many distinct keys, so
five of them still ban.

Known limits:
- A repeated wrong key is no longer throttled by a ban, so each repeat still runs one
  bcrypt compare (about 45 ms when `secret-key` is a bcrypt hash). Accepted: it costs CPU,
  not guessing strength.
- A repeated key keeps its slot alive. Five *different* stale, missing or mistyped keys
  from the shared address with no success in between still ban everyone on it.
- Pre-existing, not changed here: any successful login from an address resets its
  counter. On the shared `10.0.2.100`, a dashboard polling with the correct key keeps
  resetting it, so the five-guesses-per-30-minutes bound does not hold for that address.
  A fix would count per key fingerprint across successes; it is a separate decision.

Tests: `TestAuthenticateManagementKey_RepeatedSameWrongKeyDoesNotBan`,
`TestAuthenticateManagementKey_RepeatedKeysShareTheFiveSlots`,
`TestAuthenticateManagementKey_LocalhostIPBan_BlocksCorrectKeyDuringBan` (now five
distinct keys).

## Upstream v8.0.76 merge

Upstream added force-cooldown provenance (`forceCooldownUntil`, `quotaForceCooldownUntil`,
`nonQuotaCooldownUntil`, `credQuotaForceUntil`, `credentialRetryAfter` and the matching
`CooldownStateRecord` fields). It is ported onto this fork's design, where a credential
quota stays on the credential and a model state holds only that model's own cooldown:

- `recordCredentialQuotaLocked` records a forced credential-scoped 429 in
  `credQuotaForceUntil`; the per-model branch of `MarkResult` records a model's own force
  and non-quota deadlines.
- `credentialAvailabilityBlock` carries the two new credential-wide gates (an auth-level
  force cooldown and `credentialRetryAfter`), so selection, the scheduler shards and
  `isCredentialBlocked` still read one predicate.
- `clearDisabledCooldownStateForAuth` keeps each model state's own force deadline under
  `disable-cooling`; there is no wrapped layer to unwind.
- A model record written by a build that copied the credential quota into model states
  still restores only the model's own cooldown, now with its own force deadlines
  (`independent_*_cooldown_until`). Those fields are read, never written.

Left out, because they only act on the copied (`credentialQuotaShadow` /
`credentialQuotaPropagated`) layer this fork removed:
`propagateCredentialQuotaToModelStatesLocked`, the shadow merge in `mergeModelState`, the
unwrap loop in `clearAuthStateOnSuccess`, the saved-outer-state restore for a
credential-scoped non-quota failure under a forced credential quota, and raising
`credQuotaForceUntil` from a wrapped model record (the auth-level record carries it).

Upstream's one-line `AGENTS.md` change (it now also forbids `encoding/json` and `regexp`
in favour of `moego/json` and `moego/regexp`) is held back, because a workflow closes any
PR that touches `AGENTS.md`. The rule is followed anyway: fork-added code uses the moego
packages.

## Upstream v8.0.80 merge

`v8.0.80` was upstream `main` at merge time, so the tag was merged. Three files conflicted:

- `internal/runtime/executor/codex_websockets_execute.go`: upstream moved payload
  finalization, headers and the hosted image-generation check below its new
  session-instruction preparation (`prepareSessionInstructions`). The ultrafast guard
  (`helps.ValidateCodexServiceTier`) moved with them and still runs on the final body,
  right after the image-generation check. `codex_websockets_stream.go` and the HTTP
  executors merged cleanly with the guard in the same place.
- `internal/runtime/executor/codex_websockets_duplex.go`: `response.steer` runs the
  ultrafast guard first (fails the connection, as before), then upstream's
  `ValidateCodexSessionInstructionMarker` (rejects the frame and keeps the connection).
- `sdk/cliproxy/auth/conductor.go`: kept the `quotaReconcile` field; dropped
  `requestPrepareLocks`, which upstream folded into `refreshLocks`.

Checked beyond the conflicts: in every file both sides changed, the fork's diff against
upstream is the same before and after the merge. In `executeMixedOnce` the all-cooled
trial still runs before upstream's moved `publishSelectedAuthMetadata` and the new
`prepareRequestAuth` failure path. Upstream's plugin executor usage attribution
(`ApplyPluginExecutorAttribution`, `plugin:<id>` executor type) sits beside the fork's
plugin usage parsing in `helps/plugin_executor_usage.go`; the exporter sidecar does not
read the executor type. Codex session instructions are opt-in: a client turns them on for
a session by sending `client_metadata.cpa_session_instructions`, and later turns of an
armed websocket session can reuse the baseline without sending it again. They do not touch
`service_tier`. A `start` saves its baseline when the request is prepared, before the
ultrafast guard and upstream's own final checks, so a request those reject still leaves
the baseline for that caller and session ID (upstream ordering, not changed here).

Upstream's credential-scoped after-auth refusal (`TerminateScope: "credential"`) meets the
all-cooled round like this: a refusal before the round starts is part of the error the
round saves, so it is still returned when no recheck succeeds; a refusal of the half-open
trial itself does not change the saved error, so the request returns what it would have
returned before the trial ran (usually the cooldown 429).

## Upstream Codex mode cherry-picks (2026-12-12)

ProxD stays on the `v8.0.80` base. Four upstream commits from `v8.1.23` were cherry-picked
(`-x`, so each names its source) to support GPT-6.3 Astra's Ultra and Persistent modes:
`ffe3be244` (catalog add), `e6a095940` (catalog remove), `f54522960` (websocket usage records
inherit reasoning effort) and `d059100f2` (persistent and ultra modes). Picked in upstream's
order, the embedded catalog ends with the same single `gpt-6.3-astra` entry per Codex plan as
`v8.1.23`.

Two adaptations, both in the `d059100f2` pick:

- `internal/thinking/validate.go` conflicted: upstream's version of `ValidateConfig` has
  `userDefined` and `sameFamily` handling that ProxD's base lacks. ProxD's validation is kept
  as is, and upstream's one new rule is added in front of the capability switch: a Responses
  request to Codex whose effort is `disabled` (Codex's wire value for Persistent) passes
  through unchanged when the model declares the `persistent` mode.
- `internal/registry/model_registry.go` imports `slices`, which upstream's `cloneModelInfo`
  change uses and ProxD's base did not import.

Review follow-ups on the same branch:

- `8ba2b6830` (upstream, clean pick): extracted effort labels are cloned, so websocket
  sessions that remember per-response efforts no longer pin whole request bodies.
- `5fec95cf4` (upstream, conflicted in the embedded client catalog and its tests): named
  client templates drop `audio` from `input_modalities`, which Codex clients before 0.177
  cannot parse. ProxD's catalog is kept and `audio` removed by hand from the `gpt-6.3-astra`,
  `gpt-6.2-sol` and `gpt-5.5` templates.
- The embedded `gpt-6.3-astra` entries carry `support_configuration_update: true` and
  `native_capabilities.web_search: true` (upstream's omit both; every other Codex model and the
  live catalog have web search). Without it a hub on the embedded fallback catalog strips the
  `configuration_update` items that switch to Persistent mid-session.
- When the client catalog's default effort is missing or is a mode, the default falls back to
  the first ordinary level, not the first listed entry; a list of only modes has no default.
- The embedded client catalog keeps main's hidden `gpt-6-chat-thinking` template (upstream's
  refresh dropped it, which would list the model as visible and API-supported).
- Not changed in Go: the remote registry catalog omits `support_configuration_update` for
  `gpt-6.3-astra`. ProxD's catalog sidecar fills it in from the ChatGPT account's
  `supports_reasoning_effort_updates`, so the sidecar remains its single owner.
  When an account fetch fails or returns a malformed body, the sidecar reuses the last account
  list it fetched for the same credential and account, so a refresh never serves the catalog
  without that capability once it has been seen. If the proxy cannot even list credentials,
  the list is reused only for the credential it came from. A list with entries but no usable
  model (no non-blank string slug) also keeps it. An explicitly empty list, an unusable credential or a different
  credential or account clears it. Which credential and account is current is ordered by when
  each request started, so an older request can neither switch nor clear it after a newer one
  confirmed it. A fetched list is stored only for the current credential and account and only if
  no newer request stored first, so an overlapping failure cannot lose a good fetch. Models the
  sidecar adds from the account keep their Ultra and Persistent modes, and malformed plan or
  effort entries are ignored.
- Modes across credentials: upstream offers a model's modes from whichever credential
  registered it last, so a Free credential (no modes) registered after a Pro one hid Ultra.
  ProxD offers Ultra when any credential serving the model declares it (Codex resolves it to
  ordinary effort levels) and Persistent only when every one does (it reaches the hub as
  `disabled`, which only a credential declaring the mode accepts), in either order and also
  when credentials configure thinking explicitly.
- Not handled (as upstream): usage records for the successor of an accepted steer take the
  parent's effort, not an effort update carried in the steer's own input. Only the usage
  label is affected, and whether the upstream accepts such input on a steer is unverified.
- Size: Codex clients before 0.177 refuse a model list over 1 MiB (0.177.3 accepts more). The
  `gpt-6.3-astra` template adds about 84 KB. The Codex hub registers only Codex models, and
  the Codex Pro list built from the embedded templates is 958,869 bytes for Codex 0.162; a test
  keeps it under 1 MiB. A hub that also registered Claude and Gemini models would exceed it
  for those clients, as `main` already does once xAI, Kimi or Meta models are added.
- Not handled: a catalog giving a mode-capable model only levels below `xhigh` (for example
  `levels: [medium]` with both modes). Codex 0.177.3 would then resolve Ultra's multi-agent
  effort to `persistent`, which the hub rejects. No listed model has that shape (both Astra
  models with modes list `xhigh` and `max`).

## Upstream Codex and Claude fix cherry-picks (2026-12-12)

36 more upstream commits from `v8.0.80..v8.1.23` were cherry-picked (`-x`) in upstream order,
all clean, after a survey of the range for ProxD's deployed Codex and Claude paths. Six of them
were later reverted on the same branch after review, leaving 30 in effect; they are marked
*(reverted)* here and explained below.

- `6d703fdf4` fix(codex): sync temp file before close and rename in WriteJSONFileAtomic
- `7a5dee520` fix(claude): preserve native haiku helpers on custom base URLs
- `8cab158fe` fix(translator): preserve cache_control on Responses tool outputs for Claude
- `c71aa824e` fix(claude): preserve adjacent same-response thinking blocks in openai responses translation
- `7f22743a0` fix(codex): preserve requested Responses include values by upstream backend
- `5621004e1` fix(translator): preserve Claude max token finish reason
- `75d03aea2` fix(thinking): disable invalid Claude budgets
- `d2b7dbbdb` fix(codex): default missing Claude tool input arguments
- `f73b8132d` fix(claude): stabilize advisor system prompt placement
- `335b69879` fix(codex): handle nil auth in websocket streams
- `d71e9dcd7` fix(auth): recognize codex-acp user agents in Codex SIWC bypass
- `7ec25aaaf` fix(codex): track streamed message text deltas per output item in Chat Completions translator *(reverted)*
- `1197f549b` fix(config): preserve explicit false values for pointer-backed bool fields in YAML save
- `f35943abc` fix(auth): fix pendingBuf corruption and split-line handling in StreamRewriter
- `7075ec9ee` fix(translator): handle Claude SSE errors, tool_choice none, and allowed_tools in Responses translator *(reverted)*
- `46c3467a2` fix(codex): renew websocket read deadline on active heartbeats and new turns
- `b2e331626` fix(codex): fail over in-stream billing quota errors during bootstrap buffering *(reverted)*
- `dbe641f28` fix(watcher): keep watching config.yaml across atomic rename replacements
- `e427d6be9` fix(openai): recognize codex client headers for responses terminal events
- `4fba8f1ad` fix(management): apply per-credential model aliases immediately on field patch
- `63eb891f5` feat(claude): support configurable cloak entrypoint and system-prompt prefix *(reverted)*
- `e9b7e9acf` fix(claude): preserve and expose OAuth plan tier metadata in v8 credentials
- `d30609e11` fix(claude): align billing version and User-Agent entrypoint under stabilize-device-profile *(reverted)*
- `91dedfc5d` fix(claude): allow system role in custom base URL local token counts
- `fff7817b7` fix(codex): use a modern token estimate for gpt-6 models
- `63ae1fdcf` fix(openai): normalize non-string error.code in responses websocket error frames
- `1256eef2e` fix(claude): forward anthropic-ratelimit headers on 429 errors
- `6a44d386e` fix(claude): send current Claude Code ClientHello with X25519MLKEM768
- `a5b377eea` fix(claude): label proxy cooldown countdown as retry after
- `cc4501058` fix(helps): release TransportCache mutex before calling build in Get
- `cd81979d0` fix(registry): deduplicate per-client model registrations in ModelRegistry
- `b2e9927fc` fix(codex): complete request header passthrough for HTTP and WebSocket
- `5bb82b203` fix(util): reconcile shared property constraints across anyOf and oneOf branches *(reverted)*
- `50c994ce1` fix(codex): preserve active websocket turn attempt context on Home stream error invalidation
  (only reached under Home dispatch; a no-op on standalone hubs, kept to stay close to upstream)
- `eb589ad97` perf(claude): avoid quadratic root lookups when stripping tool_use provenance fields
- `a2f218938` fix(translator): resolve unique bare namespaced tool calls in Claude Responses translator

Left out on purpose:

- Providers ProxD does not run (Antigravity, Copilot, Gemini, Vertex, Devin, Kimi, xAI, Meta),
  plugins, Home and Decisions.
- Cloak-only Claude changes (`0fa60fe5f`, `30828f57b`, `901b3aa6c`, `bb282dba5`, `4264d35a8`):
  the Claude hub has no cloak config and Claude Code clients pass through.
- Upstream's conductor, cooldown and selection rewrites (`4957c31ca`, `a44702efb`, `37caab7d7`,
  `42b13fff4`, `de7e84f79`, `609c7e80e`, `e4c08be1c`, `73bd198bd`): ProxD owns that behaviour
  (`sdk/cliproxy/auth/conductor_cooldown.go` and the conductor's selection code).
- `06c1534ac` (it brings a Gemini test that needs `096f77932`) and `5b857eccb` (it removes
  GPT-6.1 Terra from the embedded catalog).
- Picks that a review showed misbehave against ProxD's conductor without further upstream work:
  - `ab971876b`: a client cancel during an empty-chunk EOF records `empty_stream` and cools a
    healthy credential (needs the post-bootstrap cancel check from `0956c97c7`).
  - `4aca8df3d` and `b4247e191`, which builds on it: after a cancel, a confirmed 429 with
    Retry-After that arrives next is drained unread and never cools the credential.
  - `f270c7919` and `e740a337a`: websocket overload recovery races pinned continuation replay
    (502 instead of failover) and reports one credential's Retry-After for the whole pool
    (needs `df35c451a` and `187dc5e6f`).
  - `704d76b3b` and its dependents `53e6d28df` and `a48831a90`: native passthrough derives
    the Claude prompt ID from the first message alone, so separate sessions and credentials
    with the same opening prompt share a `cc_prompt_id`, and a caller's own prompt ID is
    overwritten.
  - `6021aba94` and `883470523`, which needs its helper: atomic Claude saves rename over a
    symlinked credential file and leave its target stale.
  - Reverted after picking, because review reproduced a regression or found the pick unused:
    - `7075ec9ee`: the Claude Responses translator emits `response.failed` for an
      `overloaded_error` that follows HTTP 200, before the executor reports the error, so the
      conductor commits the stream instead of failing over to a healthy credential.
    - `b2e331626`: in-stream Codex billing errors classified as 429 let the websocket
      disconnect handler end a pinned continuation before the replay guard can ask for a fresh
      connection, and expose one credential's Retry-After while others are healthy (needs
      `df35c451a` and `187dc5e6f` first).
    - `7ec25aaaf`: streamed Chat Completions from Codex keep two states for one message when
      `output_item.added` carries only the item ID and the text delta only the output index;
      `output_item.done` then finds the state without the delta and repeats the text
      (`AlphaAlpha`). The later upstream translator commits do not address it. ProxD's Codex
      clients use native Responses, which this translator does not touch.
    - `63eb891f5` and `d30609e11`, which needs its User-Agent helper: cloak-only configuration
      (including a system-prompt prefix file reader) that the Claude hub does not use, shipped
      without its follow-up fix `4264d35a8` for the `sdk-cli` entrypoint; `d30609e11` only acts
      under `stabilize-device-profile`, which the hub leaves off.
    - `5bb82b203`: merging `anyOf`/`oneOf` branches for Claude tool schemas drops differing
      nested `properties` while keeping `required` and `additionalProperties: false`, so a
      nested object can become impossible to satisfy, and it skips boolean `true` branches, so
      a branch that allows anything no longer stops a property being narrowed to one value.
      Claude Code passthrough does not use this conversion.
    - Reverting `7075ec9ee` also removes `a2f218938`'s alias for the unfiltered tool winners
      and its `allowed_tools` subtest, both of which only made sense with that filter.

Still to port by hand against ProxD's conductor: `4b6f627dd` (ChatGPT
`subscription_sharing_usage_limit_exceeded` as a quota 429), `df35c451a` and `187dc5e6f`
(overload Retry-After and websocket failover), `2d992d12e` (zero-byte Codex refresh failures
as pre-send), `6065b82d0` (null reasoning effort on Chat Completions) and `e171b9ec8` (disable
Claude credentials on `account_on_hold`).
