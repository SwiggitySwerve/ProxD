#!/usr/bin/env bash
# Same-session failover, then a plan upgrade while the other credential runs out.
# Only the two fake Claude credentials in the isolated staging pod are used.
set -euo pipefail
. "$(dirname "$0")/common.sh"
require_stack

sed -i 's|^    quota-reconcile: .*$|    quota-reconcile: {codex: {mode: clear}, claude: {mode: clear}}|' "$DATA_DIR/config.yaml"
restart_proxy
mock_reset

session="same session across both limits"
check_stream() {
  local body
  body=$(claude_request '"stream":true' "$session")
  check "$1 served the stream" grep -Fq "$2" <<<"$body"
  check "exactly one completed message" test "$(grep -c '^event: message_stop' <<<"$body")" = 1
  if grep -Eq '^event: error|rate_limit_error|model_cooldown' <<<"$body"; then
    fail "a failed attempt leaked into the stream"
  fi
}

body=$(claude_request '' "$session")
check "session starts on A" jq -e --arg c "$CRED_A" '.content[0].text | endswith($c)' <<<"$body"
mock_set "$CRED_A" rejected-5h '"reset_in":16339,"retry_after":16339' >/dev/null
check_stream B "$CRED_B"
body=$(claude_request '' "$session")
check "next request stays on B" jq -e --arg c "$CRED_B" '.content[0].text | endswith($c)' <<<"$body"
check "A was skipped after its first rejection" jq -e 'map(.status) == [200,429]' <<<"$(mock_log "$CRED_A")"

mock_set "$CRED_A" allowed-weekly '"reset_in":259200' >/dev/null
mock_set "$CRED_B" rejected-7d '"reset_in":345600,"retry_after":345600' >/dev/null
check_stream A "$CRED_A"
# A second trial is forbidden for 60s. A must already be routable through normal selection.
body=$(claude_request '' "$session")
check "immediate follow-up reaches A" jq -e --arg c "$CRED_A" '.content[0].text | endswith($c)' <<<"$body"
check "only B is still blocked" jq -e '
  [.files[] | select(.provider == "claude" and .quota_blocked) | (.priority // 0)] == [0]
' < <(curl -fsS -H "Authorization: Bearer $(mgmt_key)" "$(proxy_url)/v8/management/credentials")

# An explicit verification can recover A even while B is healthy.
restart_proxy
mock_reset
mock_set "$CRED_A" rejected-5h '"reset_in":16339,"retry_after":16339' >/dev/null
claude_request '' "$session" >/dev/null
idx=$(curl -fsS -H "Authorization: Bearer $(mgmt_key)" "$(proxy_url)/v8/management/credentials" |
  jq -er '.files[] | select(.provider == "claude" and .priority == 10 and .quota_blocked) | .auth_index')
mock_set "$CRED_A" allowed-weekly '"reset_in":259200' >/dev/null
verified=$(curl -fsS -H "Authorization: Bearer $(mgmt_key)" -H 'Content-Type: application/json' \
  -d "$(jq -cn --arg idx "$idx" '{auth_index:$idx,model:"claude-staging-model"}')" \
  "$(proxy_url)/v8/management/credentials/verify")
check "manual verification clears A's stale block" jq -e \
  '.verified == true and .credential.quota_blocked == false' <<<"$verified"
body=$(claude_request '' "new session after verification")
check "normal selection can use A immediately" jq -e --arg c "$CRED_A" '.content[0].text | endswith($c)' <<<"$body"
echo "PASS"
