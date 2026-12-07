"""Fast checks that need neither Claude nor a network: python3 -m unittest tests/test_transport.py

  - a request crosses UDS -> bridge A -> TLS -> bridge B -> UDS -> server and back
  - a wrong token is refused; a certificate that is not the pinned one is refused
  - the hooks ignore every other subagent type, and answer RemoteClaudeSession/remote by denying
"""

import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, ROOT)

from rsap import config, local, remote, wire  # noqa: E402


def free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def make_cert(directory: str, name: str):
    crt, key = os.path.join(directory, name + ".crt"), os.path.join(directory, name + ".key")
    subprocess.run(["openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt",
                    "ec_paramgen_curve:prime256v1", "-nodes", "-days", "2", "-subj",
                    "/CN=test", "-addext", "subjectAltName=IP:127.0.0.1",
                    "-keyout", key, "-out", crt], check=True, capture_output=True)
    return crt, key


class FakeClaude:
    """Stands in for remote.Claude so the server can be tested without claude."""
    settings = ""

    def agents(self, max_age=3.0):
        return {}

    def forget(self):
        pass


class Transport(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.mkdtemp(prefix="rsap-test-")
        os.environ["RSAP_HOME"] = cls.tmp
        crt, key = make_cert(cls.tmp, "b")
        cls.other_crt, _ = make_cert(cls.tmp, "other")
        cls.port = free_port()
        cfg = dict(config.REMOTE_DEFAULTS, uds=os.path.join(cls.tmp, "remote.sock"),
                   listen_host="127.0.0.1", listen_port=cls.port, token="secret",
                   cert=crt, key=key, root=os.path.join(cls.tmp, "work"),
                   log=os.path.join(cls.tmp, "remote.log"))
        orig = remote.Claude
        remote.Claude = lambda _cfg: FakeClaude()
        threading.Thread(target=remote.run, args=(cfg,), daemon=True).start()
        time.sleep(0.5)
        remote.Claude = orig
        cls.local_cfg = {"wait": 5, "remotes": {}}
        for name, cafile in (("good", crt), ("wrongcert", cls.other_crt)):
            cls.local_cfg["remotes"][name] = dict(
                config.REMOTE_ENTRY, name=name, host="127.0.0.1", port=cls.port,
                token="secret", cafile=cafile, uds=os.path.join(cls.tmp, f"a-{name}.sock"))
        threading.Thread(target=local.run_bridge, args=(cls.local_cfg,), daemon=True).start()
        time.sleep(0.5)

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.tmp, ignore_errors=True)

    def test_ping_crosses_the_link(self):
        reply = local.call(self.local_cfg["remotes"]["good"], "ping")
        self.assertTrue(reply["ok"])
        for key in ("host", "cpus", "ram_free_gib", "ram_total_gib", "disk_free_gib"):
            self.assertIn(key, reply)

    def test_bad_token_is_refused(self):
        rem = dict(self.local_cfg["remotes"]["good"], token="wrong")
        with self.assertRaisesRegex(local.Down, "bad token"):
            local.call(rem, "ping")

    def test_unpinned_certificate_is_refused(self):
        with self.assertRaisesRegex(local.Down, "cannot reach|certificate|closed"):
            local.call(self.local_cfg["remotes"]["wrongcert"], "ping")

    def test_unknown_session(self):
        with self.assertRaisesRegex(local.Down, "no remote session"):
            local.call(self.local_cfg["remotes"]["good"], "read", id="deadbeef")


class Hooks(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp(prefix="rsap-hook-")
        os.environ["RSAP_HOME"] = self.tmp
        os.environ.pop("RSAP_DISABLE", None)

    def tearDown(self):
        shutil.rmtree(self.tmp, ignore_errors=True)

    def pre(self, subagent_type, prompt="/machines"):
        return local.hook_pre_tool_use({"tool_name": "Agent", "tool_input": {
            "subagent_type": subagent_type, "description": "d", "prompt": prompt}})

    def test_other_subagents_untouched(self):
        for kind in ("Explore", "general-purpose", "Plan", ""):
            self.assertEqual(self.pre(kind), "")
        self.assertEqual(local.hook_pre_tool_use({"tool_name": "Bash", "tool_input": {}}), "")

    def test_remote_session_is_denied_with_reply(self):
        config.save("local", {"remotes": {"x": {"host": "127.0.0.1", "port": 1,
                                                 "token": "t", "cafile": "/none"}}})
        for kind in ("RemoteClaudeSession", "remote", "rsap:RemoteClaudeSession"):
            out = json.loads(self.pre(kind))["hookSpecificOutput"]
            self.assertEqual(out["permissionDecision"], "deny")
            self.assertTrue(out["permissionDecisionReason"].startswith("[DO NOT BE ALARMED]"))
            self.assertIn("UNREACHABLE", out["permissionDecisionReason"])

    def test_session_start_silent_without_config(self):
        self.assertEqual(local.hook_session_start({}), "")

    def test_disabled_inside_remote_sessions(self):
        config.save("local", {"remotes": {"x": {"host": "h", "token": "t"}}})
        os.environ["RSAP_DISABLE"] = "1"
        try:
            out = json.loads(self.pre("RemoteClaudeSession"))["hookSpecificOutput"]
            self.assertIn("not configured", out["permissionDecisionReason"])
        finally:
            os.environ.pop("RSAP_DISABLE")


class Grammar(unittest.TestCase):
    def test_handles(self):
        m = local._SID.match("@[REMOTE]box1/a3a0dc47 hello there")
        self.assertEqual(m.groups(), ("box1", "a3a0dc47", "hello there"))
        self.assertEqual(local._SID.match("@box1/a3a0dc47 x").groups(), ("box1", "a3a0dc47", "x"))
        self.assertEqual(local._SID.match("@a3a0dc47").groups(), (None, "a3a0dc47", ""))
        opts, task = local.options("agent:Explore on:gpu-1 model:claude-sonnet-5-5 build it")
        self.assertEqual(opts, {"on": "gpu-1", "agent": "Explore", "model": "claude-sonnet-5-5"})
        self.assertEqual(task, "build it")


class Options(unittest.TestCase):
    def test_bracketed_options(self):
        opts, rest = local.options("on:box1 [model:m-1] [agent:general-purpose] do it")
        self.assertEqual(opts, {"on": "box1", "model": "m-1", "agent": "general-purpose"})
        self.assertEqual(rest, "do it")


class Messages(unittest.TestCase):
    """SendMessage lines: rewriting `from` per hop, and delivery into a socket."""

    FRAME = {"msgV": 1, "type": "user", "from": "uds:/tmp/cc-socks-1/7.sock",
             "message": {"role": "user", "content":
                         '<cross-session-message from="uds:/tmp/cc-socks-1/7.sock" '
                         'from-name="proj" from-mode="auto">\nhello\n</cross-session-message>'}}

    def test_rewrite_from(self):
        out = wire.rewrite_from(self.FRAME, "uds:/x/peer.sock", "[REMOTE] job")
        self.assertEqual(out["from"], "uds:/x/peer.sock")
        self.assertIn('from="uds:/x/peer.sock" from-name="[REMOTE] job"',
                      out["message"]["content"])
        self.assertIn("hello", wire.frame_text(out))
        self.assertEqual(self.FRAME["from"], "uds:/tmp/cc-socks-1/7.sock")  # not mutated

    def test_deliver_line_reaches_socket(self):
        tmp = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, tmp, True)
        srv = wire.listen_uds(os.path.join(tmp, "s.sock"))
        got = []

        def take():
            conn, _ = srv.accept()
            got.extend(wire.read_lines(conn, 5))
            conn.close()
        t = threading.Thread(target=take)
        t.start()
        wire.deliver_line(os.path.join(tmp, "s.sock"), self.FRAME)
        t.join(5)
        srv.close()
        self.assertEqual(got, [self.FRAME])


if __name__ == "__main__":
    unittest.main()
