"""Black-box test of proxd-rerank against a stub management API.

Run: python3 -m unittest deploy/local/sidecars/rerank/test_rerank.py
"""
import json
import os
import subprocess
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path

SCRIPT = Path(__file__).with_name("proxd-rerank")
CREDS = [
    {"name": "a.json", "email": "a@example.test", "provider": "claude", "auth_index": "ia", "priority": 100},
    {"name": "b.json", "email": "b@example.test", "provider": "claude", "auth_index": "ib", "priority": 100},
    {"name": "c.json", "email": "c@example.test", "provider": "claude", "auth_index": "ic", "priority": 100},
]
# prox-history's GET /v1/accounts: b's reading is current and fully used, a's polls are failing,
# and c is not in it.
HISTORY = {"accounts": [
    {"provider": "claude", "instanceId": "stub", "email": "b@example.test", "status": "ok",
     "observedAtMs": 1_767_225_600_000,
     "windows": [{"id": "five-hour", "remainingPercent": 90, "resetAtMs": 1_767_229_200_000},
                 {"id": "seven-day", "remainingPercent": 0, "resetAtMs": 1_767_398_400_000},
                 {"id": "seven-day-fable", "remainingPercent": 50, "resetAtMs": 1_767_398_400_000}],
     "extraUsage": {"isEnabled": True, "monthlyLimit": 5000, "usedCredits": 1250},
     "dollarWindows": []},
    {"provider": "claude", "instanceId": "stub", "email": "a@example.test", "status": "error",
     "observedAtMs": 1_767_225_000_000,
     "windows": [{"id": "seven-day", "remainingPercent": 10, "resetAtMs": 1_767_398_400_000}]},
]}


class Stub(BaseHTTPRequestHandler):
    seen = []  # (method, path, user-agent sent to upstream)
    history_down = False
    history_redirect = False

    def _send(self, obj):
        body = json.dumps(obj).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        Stub.seen.append(("GET", self.path, self.headers.get("Authorization")))
        if Stub.history_down and self.path.startswith("/v1/accounts"):
            self.send_error(503)
            return
        if Stub.history_redirect and self.path.startswith("/v1/accounts"):
            self.send_response(302)
            self.send_header("Location", "/elsewhere")
            self.send_header("Content-Length", "0")
            self.end_headers()
            return
        self._send(HISTORY if self.path.startswith("/v1/accounts") else {"files": CREDS})

    def do_POST(self):
        Stub.seen.append(("POST", self.path, None))
        self._send({"status_code": 429, "body": ""})

    def do_PATCH(self):
        Stub.seen.append(("PATCH", self.path, None))
        self._send({})

    def log_message(self, *args):
        pass


class RerankReadOnly(unittest.TestCase):
    def run_rerank(self, prefix):
        """One run against the stub, with the paths given in <prefix>* variables; returns state accounts."""
        Stub.seen.clear()
        srv = HTTPServer(("127.0.0.1", 0), Stub)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            key = tmp / "key"
            key.write_text("test-key\n")
            instances = tmp / "instances.json"
            instances.write_text(json.dumps({"instances": [{
                "id": "stub", "provider": "claude", "base_url": f"http://127.0.0.1:{srv.server_port}",
                "management_path": "/m"}]}))
            state = tmp / "state.json"
            state.write_text(json.dumps({"updated_at": 1000.0, "accounts": [
                {"provider": "claude", "account": "a@example.test", "rank": 1, "priority": 100, "limited": False,
                 "used_percent": 40, "reset_at": 5000.0}]}))
            env = {k: v for k, v in os.environ.items() if not k.startswith(("PROXD_", "CLI_PROXY_"))}
            env.update({"HOME": str(tmp), f"{prefix}INSTANCES": str(instances), f"{prefix}MANAGEMENT_KEY_FILE": str(key),
                        f"{prefix}RERANK_STATE": str(state),
                        "PROXD_HISTORY_URL": f"http://127.0.0.1:{srv.server_port}"})
            subprocess.run([str(SCRIPT)], env=env, check=True, capture_output=True)
            accounts = {a["account"]: a for a in json.loads(state.read_text())["accounts"]}
        srv.shutdown()
        return accounts

    def tearDown(self):
        Stub.history_down = Stub.history_redirect = False

    def test_history_redirect_is_not_followed(self):
        Stub.history_redirect = True
        accounts = self.run_rerank("PROXD_")
        self.assertNotIn("/elsewhere", [p for _, p, _ in Stub.seen])
        self.assertEqual({a["probe_status"] for a in accounts.values()}, {"unknown"})

    def test_history_down_is_read_once_and_every_claude_probe_is_unknown(self):
        Stub.history_down = True
        accounts = self.run_rerank("PROXD_")
        self.assertEqual(len([p for _, p, _ in Stub.seen if p.startswith("/v1/accounts")]), 1)
        self.assertEqual({a["probe_status"] for a in accounts.values()}, {"unknown"})

    def test_pre_rename_env_names_still_apply(self):
        accounts = self.run_rerank("CLI_PROXY_")
        self.assertEqual(len(accounts), 3)

    def test_claude_comes_from_prox_history_and_is_never_read_upstream(self):
        accounts = self.run_rerank("PROXD_")
        # One prox-history read with the management key; no usage relay POST, no PATCH, ever.
        self.assertEqual({m for m, _, _ in Stub.seen}, {"GET"})
        self.assertEqual([auth for m, path, auth in Stub.seen if path.startswith("/v1/accounts")],
                         ["Bearer test-key"])
        b = accounts["b@example.test"]
        self.assertEqual((b["used_percent"], b["reset_at"], b["observed_at"]),
                         (100, 1_767_398_400.0, 1_767_225_600.0))
        self.assertEqual((b["extra_usage_enabled"], b["extra_usage_monthly_limit_usd"], b["extra_usage_used_usd"]),
                         (True, 50.0, 12.5))

    def test_failed_probe_is_unknown_and_nothing_is_patched(self):
        accounts = self.run_rerank("PROXD_")
        self.assertNotIn("PATCH", {m for m, _, _ in Stub.seen})
        a, b, c = (accounts[f"{x}@example.test"] for x in "abc")
        # a: probe failed, keeps its previous reading and age; not limited, not re-timed
        self.assertEqual((a["probe_status"], a["limited"], a["used_percent"], a["observed_at"]),
                         ("unknown", False, 40, 1000.0))
        self.assertEqual(a["reset_at"], 5000.0)
        # c: probe failed and there was no history: unknown, still not limited
        self.assertEqual((c["probe_status"], c["limited"], c["reset_at"], c["observed_at"]),
                         ("unknown", False, None, None))
        # b: probe succeeded at 100% used: genuinely limited, sinks below the unknowns
        self.assertEqual((b["probe_status"], b["limited"]), ("ok", True))
        self.assertEqual(b["rank"], 3)
        # priorities in state are the proxy's own values, untouched
        self.assertEqual({x["priority"] for x in accounts.values()}, {100})


if __name__ == "__main__":
    unittest.main()
