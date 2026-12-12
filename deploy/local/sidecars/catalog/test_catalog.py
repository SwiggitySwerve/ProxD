"""Tests for proxd-catalog. Run: python3 -m unittest deploy/local/sidecars/catalog/test_catalog.py

The sidecar must reach the ultrafast account only through the proxy's
POST /v8/management/requests/api-call (token substituted by the proxy) and must
never open an auth file. A fake management server stands in for the proxy.
"""
import builtins
import importlib.machinery
import importlib.util
import json
import os
import pathlib
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

SCRIPT = pathlib.Path(__file__).with_name("proxd-catalog")
KEY = "test-management-key"
CREDENTIAL = "codex-placeholder-target.json"
ACCOUNT_ID = "acct-placeholder-0001"
AUTH_INDEX = "idx-target-0001"
MODELS = [{"slug": "gpt-9", "visibility": "list", "context_window": 123456}]


def models_reply(models):
    return {"status_code": 200, "header": {}, "body": json.dumps({"models": models})}


class Gate:
    """A fake-proxy answer that holds its request until released, then returns value."""

    def __init__(self, value):
        self.value = value
        self.entered = threading.Event()
        self.opened = threading.Event()

    def __call__(self):
        self.entered.set()
        assert self.opened.wait(10), "gate never released"
        return self.value


class Fetch:
    """load_account_models() on a thread, started and held at gate until release()."""

    def __init__(self, catalog, gate):
        self.catalog = catalog
        self.gate = gate
        self.models = None
        self.thread = threading.Thread(target=self._run, daemon=True)
        self.thread.start()
        assert gate.entered.wait(10), "fetch never reached its gate"

    def _run(self):
        self.models = self.catalog.load_account_models()

    def release(self):
        self.gate.opened.set()

    def result(self):
        self.thread.join(10)
        return self.models


def load_module():
    loader = importlib.machinery.SourceFileLoader("proxd_catalog_under_test", str(SCRIPT))
    spec = importlib.util.spec_from_loader(loader.name, loader)
    module = importlib.util.module_from_spec(spec)
    loader.exec_module(module)
    return module


class FakeProxy:
    """Records management calls and answers GET /credentials and POST /requests/api-call."""

    def __init__(self, credentials, api_call_reply=None):
        self.credentials = credentials
        self.api_call_reply = api_call_reply or {"status_code": 200, "header": {}, "body": json.dumps({"models": MODELS})}
        self.calls = []
        self.during_api_call = None  # runs once while an api-call is in flight
        outer = self

        class Handler(BaseHTTPRequestHandler):
            def _record(self, body=None):
                outer.calls.append({"method": self.command, "path": self.path, "auth": self.headers.get("Authorization"), "body": body})

            def _reply(self, payload):
                data = json.dumps(payload).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def do_GET(self):
                self._record()
                if self.path == "/v8/management/credentials":
                    files = outer.credentials
                    self._reply({"files": files() if callable(files) else files})
                else:
                    self.send_error(404)

            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))) or b"{}")
                self._record(body)
                if self.path == "/v8/management/requests/api-call":
                    hook, outer.during_api_call = outer.during_api_call, None
                    if hook:
                        hook()
                    reply = outer.api_call_reply
                    self._reply(reply() if callable(reply) else reply)
                else:
                    self.send_error(404)

            def log_message(self, *args):
                pass

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.base_url = "http://127.0.0.1:%d" % self.server.server_port
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def close(self):
        self.server.shutdown()
        self.server.server_close()

    def api_calls(self):
        return [c for c in self.calls if c["method"] == "POST"]


def credential(name=CREDENTIAL, provider="codex", disabled=False, account_id=ACCOUNT_ID):
    return {"name": name, "provider": provider, "disabled": disabled, "auth_index": AUTH_INDEX,
            "id_token": {"chatgpt_account_id": account_id, "plan_type": "pro"}}


class CatalogTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.home = pathlib.Path(self.tmp.name)  # empty HOME: any auth-file read finds nothing
        self.key_file = self.home / "management-key"
        self.key_file.write_text(KEY + "\n")
        self.proxies = []
        self.opened = []
        real_open, real_read_text = builtins.open, pathlib.Path.read_text

        def spy_open(file, *args, **kwargs):
            self.opened.append(str(file))
            return real_open(file, *args, **kwargs)

        def spy_read_text(path, *args, **kwargs):
            self.opened.append(str(path))
            return real_read_text(path, *args, **kwargs)

        builtins.open, pathlib.Path.read_text = spy_open, spy_read_text
        self.addCleanup(setattr, builtins, "open", real_open)
        self.addCleanup(setattr, pathlib.Path, "read_text", real_read_text)

    def start(self, credentials, api_call_reply=None, config=None):
        proxy = FakeProxy(credentials, api_call_reply)
        self.proxies.append(proxy)
        self.addCleanup(proxy.close)
        instances = self.home / "instances.json"
        instances.write_text(json.dumps({"instances": [
            {"id": "claude-primary", "provider": "claude", "base_url": "http://127.0.0.1:1", "management_path": "/v8/management"},
            {"id": "codex-primary", "provider": "codex", "base_url": proxy.base_url, "management_path": "/v8/management"},
        ]}))
        cfg = {"credential": CREDENTIAL, "management_key_file": str(self.key_file)}
        cfg.update(config or {})
        config_file = self.home / "catalog.json"
        config_file.write_text(json.dumps(cfg))
        os.environ["PROXD_INSTANCES"] = str(instances)
        os.environ["PROXD_CATALOG_CONFIG"] = str(config_file)
        self.addCleanup(os.environ.pop, "PROXD_INSTANCES", None)
        self.addCleanup(os.environ.pop, "PROXD_CATALOG_CONFIG", None)
        return proxy, load_module()

    def test_fetches_models_through_api_call_with_token_placeholder(self):
        proxy, catalog = self.start([credential(), credential(name="codex-placeholder-other.json")])
        self.assertEqual(catalog.load_account_models(), MODELS)
        (call,) = proxy.api_calls()
        self.assertEqual(call["path"], "/v8/management/requests/api-call")
        self.assertEqual(call["auth"], "Bearer " + KEY)
        body = call["body"]
        self.assertEqual(body["auth_index"], AUTH_INDEX)
        self.assertEqual(body["method"], "GET")
        self.assertTrue(body["url"].startswith("https://chatgpt.com/backend-api/codex/models"))
        self.assertEqual(body["header"]["Authorization"], "Bearer $TOKEN$")
        self.assertEqual(body["header"]["Chatgpt-Account-Id"], ACCOUNT_ID)

    def test_never_opens_an_auth_file(self):
        _, catalog = self.start([credential()])
        self.opened.clear()
        self.assertEqual(catalog.load_account_models(), MODELS)
        self.assertEqual([p for p in self.opened if "auth" in p.lower().replace("authorization", "")], [])
        source = SCRIPT.read_text()
        for needle in ("access_token", "cli-proxy-api/auth", "proxd/codex/auth", "ULTRAFAST_AUTH", "@"):
            self.assertNotIn(needle, source)

    def test_no_account_models_when_credential_is_unavailable(self):
        for name, creds, config in [
            ("disabled", [credential(disabled=True)], None),
            ("wrong provider", [credential(provider="claude")], None),
            ("not listed", [credential(name="codex-placeholder-other.json")], None),
            ("not configured", [credential()], {"credential": ""}),
            ("no account id", [credential(account_id="")], None),
        ]:
            with self.subTest(name):
                proxy, catalog = self.start(creds, config=config)
                self.assertEqual(catalog.load_account_models(), [])
                self.assertEqual(proxy.api_calls(), [])

    def test_failed_upstream_keeps_catalog_unchanged(self):
        for name, reply in [
            ("non-200", {"status_code": 429, "header": {}, "body": "{}"}),
            ("not json", {"status_code": 200, "header": {}, "body": "<html>"}),
        ]:
            with self.subTest(name):
                _, catalog = self.start([credential()], api_call_reply=reply)
                self.assertEqual(catalog.load_account_models(), [])

    def test_failed_refresh_keeps_the_last_account_models(self):
        # A failed account fetch must not strip account-derived capabilities (effort updates)
        # from a catalog the hub would otherwise accept.
        for name, reply in [
            ("non-200", {"status_code": 429, "header": {}, "body": "{}"}),
            ("not json", {"status_code": 200, "header": {}, "body": "<html>"}),
        ]:
            with self.subTest(name):
                proxy, catalog = self.start([credential()])
                self.assertEqual(catalog.load_account_models(), MODELS)
                proxy.api_call_reply = reply
                self.assertEqual(catalog.load_account_models(), MODELS)

    def test_unreachable_proxy_keeps_the_last_account_models(self):
        proxy, catalog = self.start([credential()])
        self.assertEqual(catalog.load_account_models(), MODELS)
        proxy.close()
        self.assertEqual(catalog.load_account_models(), MODELS)

    def test_malformed_success_keeps_the_last_account_models(self):
        for name, body in [("empty object", "{}"), ("null models", '{"models": null}'), ("not an object", "[]")]:
            with self.subTest(name):
                proxy, catalog = self.start([credential()])
                self.assertEqual(catalog.load_account_models(), MODELS)
                proxy.api_call_reply = {"status_code": 200, "header": {}, "body": body}
                self.assertEqual(catalog.load_account_models(), MODELS)

    def test_explicitly_empty_models_clear_the_last_account_models(self):
        proxy, catalog = self.start([credential()])
        self.assertEqual(catalog.load_account_models(), MODELS)
        proxy.api_call_reply = {"status_code": 200, "header": {}, "body": '{"models": []}'}
        self.assertEqual(catalog.load_account_models(), [])
        proxy.api_call_reply = {"status_code": 429, "header": {}, "body": "{}"}
        self.assertEqual(catalog.load_account_models(), [])

    def test_failed_fetch_for_another_credential_does_not_reuse_the_last_models(self):
        proxy, catalog = self.start([credential()])
        self.assertEqual(catalog.load_account_models(), MODELS)
        other = credential(name="codex-placeholder-other.json", account_id="acct-placeholder-0002")
        proxy.credentials = [other]
        (self.home / "catalog.json").write_text(json.dumps({"credential": other["name"], "management_key_file": str(self.key_file)}))
        proxy.api_call_reply = {"status_code": 429, "header": {}, "body": "{}"}
        self.assertEqual(catalog.load_account_models(), [])

    def test_failed_fetch_for_another_account_in_the_same_file_does_not_reuse_the_last_models(self):
        proxy, catalog = self.start([credential()])
        self.assertEqual(catalog.load_account_models(), MODELS)
        proxy.credentials = [credential(account_id="acct-placeholder-0002")]
        proxy.api_call_reply = {"status_code": 429, "header": {}, "body": "{}"}
        self.assertEqual(catalog.load_account_models(), [])

    def test_fetch_finishing_after_an_invalidation_does_not_restore_its_models(self):
        proxy, catalog = self.start([credential()])

        def disable_the_credential_mid_fetch():
            proxy.credentials = [credential(disabled=True)]
            self.assertEqual(catalog.load_account_models(), [])

        proxy.during_api_call = disable_the_credential_mid_fetch
        self.assertEqual(catalog.load_account_models(), MODELS)
        proxy.close()
        self.assertEqual(catalog.load_account_models(), [])

    def test_unreachable_proxy_after_a_credential_switch_does_not_reuse_the_last_models(self):
        proxy, catalog = self.start([credential()])
        self.assertEqual(catalog.load_account_models(), MODELS)
        (self.home / "catalog.json").write_text(json.dumps({"credential": "codex-placeholder-other.json", "management_key_file": str(self.key_file)}))
        proxy.close()
        self.assertEqual(catalog.load_account_models(), [])

    def test_account_change_drops_the_last_models_even_if_the_proxy_then_fails(self):
        proxy, catalog = self.start([credential()])
        self.assertEqual(catalog.load_account_models(), MODELS)
        proxy.credentials = [credential(account_id="acct-placeholder-0002")]
        proxy.api_call_reply = {"status_code": 429, "header": {}, "body": "{}"}
        self.assertEqual(catalog.load_account_models(), [])
        proxy.close()
        self.assertEqual(catalog.load_account_models(), [])

    def test_a_reply_to_an_older_request_does_not_replace_a_newer_one(self):
        proxy, catalog = self.start([credential()])
        older = [{"slug": "gpt-10", "visibility": "list"}]

        def fetch_again_then_change_the_reply():
            self.assertEqual(catalog.load_account_models(), MODELS)
            proxy.api_call_reply = {"status_code": 200, "header": {}, "body": json.dumps({"models": older})}

        proxy.during_api_call = fetch_again_then_change_the_reply
        self.assertEqual(catalog.load_account_models(), older)
        proxy.api_call_reply = {"status_code": 429, "header": {}, "body": "{}"}
        self.assertEqual(catalog.load_account_models(), MODELS)

    def test_a_newer_empty_reply_wins_over_an_older_request_finishing_first(self):
        proxy, catalog = self.start([credential()])
        first, second = Gate(models_reply(MODELS)), Gate(models_reply([]))
        replies = [first, second]
        proxy.api_call_reply = lambda: replies.pop(0)()
        older = Fetch(catalog, first)
        newer = Fetch(catalog, second)
        older.release()
        self.assertEqual(older.result(), MODELS)
        newer.release()
        self.assertEqual(newer.result(), [])
        proxy.api_call_reply = {"status_code": 429, "header": {}, "body": "{}"}
        self.assertEqual(catalog.load_account_models(), [])

    def test_an_older_credential_lookup_does_not_clear_newer_models(self):
        proxy, catalog = self.start([credential()])
        stale = Gate([credential(disabled=True)])
        lookups = [stale]
        proxy.credentials = lambda: lookups.pop(0)() if lookups else [credential()]
        older = Fetch(catalog, stale)
        self.assertEqual(catalog.load_account_models(), MODELS)
        older.release()
        self.assertEqual(older.result(), [])
        proxy.api_call_reply = {"status_code": 429, "header": {}, "body": "{}"}
        self.assertEqual(catalog.load_account_models(), MODELS)

    def test_an_older_reply_for_another_account_does_not_land_after_the_switch(self):
        proxy, catalog = self.start([credential()])
        held = Gate(models_reply(MODELS))
        replies = [held]
        proxy.api_call_reply = lambda: replies.pop(0)() if replies else {"status_code": 429, "header": {}, "body": "{}"}
        older = Fetch(catalog, held)
        proxy.credentials = [credential(account_id="acct-placeholder-0002")]
        self.assertEqual(catalog.load_account_models(), [])
        older.release()
        self.assertEqual(older.result(), MODELS)
        proxy.close()
        self.assertEqual(catalog.load_account_models(), [])

    def test_a_list_with_no_usable_models_keeps_the_last_account_models(self):
        proxy, catalog = self.start([credential()])
        self.assertEqual(catalog.load_account_models(), MODELS)
        proxy.api_call_reply = {"status_code": 200, "header": {}, "body": json.dumps({"models": [None, {}]})}
        self.assertEqual(catalog.load_account_models(), MODELS)
        proxy.api_call_reply = {"status_code": 429, "header": {}, "body": "{}"}
        self.assertEqual(catalog.load_account_models(), MODELS)

    def test_an_older_lookup_of_another_account_does_not_replace_a_newer_confirmation(self):
        proxy, catalog = self.start([credential(account_id="acct-placeholder-0002")])
        self.assertEqual(catalog.load_account_models(), MODELS)
        stale = Gate([credential()])
        lookups = [stale]
        proxy.credentials = lambda: lookups.pop(0)() if lookups else [credential(account_id="acct-placeholder-0002")]
        older = Fetch(catalog, stale)
        proxy.api_call_reply = {"status_code": 429, "header": {}, "body": "{}"}
        self.assertEqual(catalog.load_account_models(), MODELS)
        proxy.api_call_reply = models_reply([{"slug": "gpt-other-account", "visibility": "list"}])
        older.release()
        older.result()
        proxy.close()
        self.assertEqual(catalog.load_account_models(), MODELS)

    def test_an_older_disabled_lookup_does_not_clear_a_newer_confirmation(self):
        proxy, catalog = self.start([credential()])
        self.assertEqual(catalog.load_account_models(), MODELS)
        stale = Gate([credential(disabled=True)])
        lookups = [stale]
        proxy.credentials = lambda: lookups.pop(0)() if lookups else [credential()]
        older = Fetch(catalog, stale)
        proxy.api_call_reply = {"status_code": 429, "header": {}, "body": "{}"}
        self.assertEqual(catalog.load_account_models(), MODELS)
        older.release()
        self.assertEqual(older.result(), [])
        self.assertEqual(catalog.load_account_models(), MODELS)

    def test_models_without_a_usable_slug_are_not_cached(self):
        proxy, catalog = self.start([credential()])
        self.assertEqual(catalog.load_account_models(), MODELS)
        for bad in [["bad"], "", "  ", 7]:
            with self.subTest(slug=bad):
                proxy.api_call_reply = models_reply([{"slug": bad}])
                self.assertEqual(catalog.load_account_models(), MODELS)
        proxy.api_call_reply = {"status_code": 429, "header": {}, "body": "{}"}
        self.assertEqual(catalog.load_account_models(), MODELS)

    def test_an_overlapping_failure_does_not_lose_the_first_successful_fetch(self):
        proxy, catalog = self.start([credential()])
        held = Gate(models_reply(MODELS))
        replies = [held]
        proxy.api_call_reply = lambda: replies.pop(0)() if replies else {"status_code": 429, "header": {}, "body": "{}"}
        first = Fetch(catalog, held)
        self.assertEqual(catalog.load_account_models(), [])
        first.release()
        self.assertEqual(first.result(), MODELS)
        self.assertEqual(catalog.load_account_models(), MODELS)

    def test_malformed_plans_and_levels_do_not_break_the_registry(self):
        bad = {"slug": "gpt-9-new", "available_in_plans": [["pro"], "plus"],
               "supported_reasoning_levels": [{"effort": ["high"]}, {"effort": "high"}]}
        registry = {}
        load_module().apply_current_gpt_models(registry, [bad])
        self.assertEqual([m["id"] for m in registry["codex-plus"]], ["gpt-9-new"])
        self.assertEqual(registry["codex-plus"][0]["thinking"]["levels"], ["high"])

    def test_new_account_models_keep_their_modes(self):
        model = {"slug": "gpt-9-new", "available_in_plans": ["pro"], "supported_reasoning_levels": [
            {"effort": "high"}, {"effort": "max"}, {"effort": "ultra"}, {"effort": "persistent"}]}
        registry = {}
        load_module().apply_current_gpt_models(registry, [model])
        self.assertEqual(registry["codex-pro"][0]["thinking"], {"levels": ["high", "max"], "modes": ["ultra", "persistent"]})

    def test_unavailable_credential_drops_the_last_account_models(self):
        proxy, catalog = self.start([credential()])
        self.assertEqual(catalog.load_account_models(), MODELS)
        proxy.credentials = [credential(disabled=True)]
        self.assertEqual(catalog.load_account_models(), [])

    def test_unreachable_proxy_returns_empty(self):
        proxy, catalog = self.start([credential()])
        proxy.close()
        self.assertEqual(catalog.load_account_models(), [])

    def test_proxy_base_comes_from_the_instance_map(self):
        proxy, catalog = self.start([credential()])
        self.assertEqual(catalog.proxy_base(), proxy.base_url)

    def test_fetch_client_version_unlocks_gpt_6_3(self):
        # gpt-6.3-astra declares minimal_client_version 0.177.0, but the account catalog
        # lists it only for client_version 0.177.1 and newer.
        proxy, catalog = self.start([credential()])
        catalog.load_account_models()
        (call,) = proxy.api_calls()
        version = call["body"]["url"].split("client_version=", 1)[1].split("&", 1)[0]
        self.assertGreaterEqual(tuple(int(part) for part in version.split(".")), (0, 177, 1))
        self.assertIn(version, call["body"]["header"]["User-Agent"])


def registry_with_codex_sections():
    known = {"id": "gpt-6.1-sol", "context_length": 272000}
    return {
        "claude": [{"id": "claude-opus-5-5"}],
        "codex-free": [{"id": "gpt-6-luna"}],
        "codex-team": [dict(known)],
        "codex-plus": [dict(known)],
        "codex-pro": [dict(known)],
    }


def account_model(slug, plans=None, **extra):
    model = {"slug": slug, "visibility": "list", "display_name": slug, "context_window": 500000,
             "supported_reasoning_levels": [{"effort": e} for e in ("low", "medium", "high", "xhigh", "max", "ultra")]}
    if plans is not None:
        model["available_in_plans"] = plans
    model.update(extra)
    return model


class RegistryMergeTest(unittest.TestCase):
    def setUp(self):
        self.catalog = load_module()

    def ids(self, registry, section):
        return [m.get("id") for m in registry[section]]

    def test_new_model_goes_to_every_codex_section_its_plans_map_to(self):
        registry = registry_with_codex_sections()
        self.catalog.apply_current_gpt_models(registry, [account_model("gpt-6.2-sol", ["plus", "pro", "business"])])
        for section in ("codex-team", "codex-plus", "codex-pro"):
            self.assertIn("gpt-6.2-sol", self.ids(registry, section), section)
        self.assertNotIn("gpt-6.2-sol", self.ids(registry, "codex-free"))
        self.assertEqual(self.ids(registry, "claude"), ["claude-opus-5-5"])

    def test_model_without_plan_list_goes_to_the_pro_section(self):
        # The proxy serves unknown plans from codex-pro, so that is the safe default.
        for name, plans in [("missing", None), ("empty", []), ("unmapped", ["enterprise"])]:
            with self.subTest(name):
                registry = registry_with_codex_sections()
                self.catalog.apply_current_gpt_models(registry, [account_model("gpt-6.2-astra", plans)])
                self.assertIn("gpt-6.2-astra", self.ids(registry, "codex-pro"))
                for section in ("codex-free", "codex-team", "codex-plus"):
                    self.assertNotIn("gpt-6.2-astra", self.ids(registry, section), section)

    def test_new_model_lists_only_levels_the_proxy_parses(self):
        registry = registry_with_codex_sections()
        self.catalog.apply_current_gpt_models(registry, [account_model("gpt-6.2-sol", ["pro"])])
        entry = next(m for m in registry["codex-pro"] if m["id"] == "gpt-6.2-sol")
        self.assertEqual(entry["thinking"]["levels"], ["low", "medium", "high", "xhigh", "max"])

    def test_new_model_keeps_effort_updates_when_the_account_supports_them(self):
        # Without the flag the proxy strips configuration_update items (internal/thinking).
        registry = registry_with_codex_sections()
        self.catalog.apply_current_gpt_models(registry, [
            account_model("gpt-6.3-astra", ["pro"], supports_reasoning_effort_updates=True),
            account_model("gpt-6.3-luna", ["pro"]),
        ])
        by_id = {m["id"]: m for m in registry["codex-pro"]}
        self.assertIs(by_id["gpt-6.3-astra"]["support_configuration_update"], True)
        self.assertIs(by_id["gpt-6.3-luna"]["support_configuration_update"], False)

    def test_known_model_gains_effort_updates_the_account_supports(self):
        # Upstream listed gpt-6.3-astra without support_configuration_update (12 Dec 2026).
        registry = registry_with_codex_sections()
        self.catalog.apply_current_gpt_models(registry, [
            account_model("gpt-6.1-sol", ["plus"], supports_reasoning_effort_updates=True),
        ])
        (entry,) = [m for m in registry["codex-plus"] if m["id"] == "gpt-6.1-sol"]
        self.assertIs(entry["support_configuration_update"], True)
        self.assertNotIn("support_configuration_update", registry["codex-pro"][0])

    def test_listed_effort_update_setting_wins_over_the_account(self):
        registry = registry_with_codex_sections()
        registry["codex-plus"][0]["support_configuration_update"] = False
        registry["codex-pro"][0]["support_configuration_update"] = True
        self.catalog.apply_current_gpt_models(registry, [
            account_model("gpt-6.1-sol", ["plus"], supports_reasoning_effort_updates=True),
            account_model("gpt-6.1-sol", ["pro"], supports_reasoning_effort_updates=False),
        ])
        self.assertIs(registry["codex-plus"][0]["support_configuration_update"], False)
        self.assertIs(registry["codex-pro"][0]["support_configuration_update"], True)

    def test_known_model_context_is_raised_in_its_plan_sections(self):
        registry = registry_with_codex_sections()
        self.catalog.apply_current_gpt_models(registry, [account_model("gpt-6.1-sol", ["plus", "pro"])])
        for section in ("codex-plus", "codex-pro"):
            (entry,) = [m for m in registry[section] if m["id"] == "gpt-6.1-sol"]
            self.assertEqual(entry["context_length"], 500000, section)
        self.assertEqual(registry["codex-team"][0]["context_length"], 272000)


if __name__ == "__main__":
    unittest.main()
