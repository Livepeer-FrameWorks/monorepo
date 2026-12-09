#!/usr/bin/env python3
"""Checks mist_api.py and its callers against a fake Mist that authorizes each
connection on its own. A fake docker runs the edge's curl on this machine."""

import hashlib
import http.server
import json
import os
import pathlib
import re
import subprocess
import sys
import tempfile
import threading
import unittest
import urllib.parse

HERE = pathlib.Path(__file__).resolve().parent
REPO = HERE.parents[1]
USERNAME = "made-up-user"
PASSWORD = 'made-up "pass" word'

FAKE_DOCKER = r"""#!/usr/bin/env python3
import json, os, sys
args = sys.argv[1:]
with open(os.environ["FAKE_DOCKER_LOG"], "a") as log:
    log.write(json.dumps(args) + "\n")
if args[0] == "inspect":
    print(json.dumps([{"Config": {"Env": json.loads(os.environ["FAKE_EDGE_ENV"])}}]))
    sys.exit(0)
if args[0] == "compose" and "ps" in args:
    print("edge-container")
    sys.exit(0)
command = args[args.index("curl"):]
command = [a.replace("localhost:4242", "127.0.0.1:4242").replace("127.0.0.1:4242", os.environ["FAKE_MIST"]) for a in command]
if args[0] == "exec" and "-i" not in args:
    os.dup2(os.open(os.devnull, os.O_RDONLY), 0)
os.execvp("curl", command)
"""


def answer(challenge, password=PASSWORD):
    return hashlib.md5((hashlib.md5(password.encode()).hexdigest() + challenge).encode()).hexdigest()


class FakeMist:
    """account: whether the API account exists. trust_local: accept loopback
    without a login. challenges: the challenge of each request in turn, the
    last one repeating. unclear: how a reply to a command fails after the
    command ran ("close", "status", "text", "unknown" or "missing")."""

    def __init__(self, trust_local=False, challenges=("one",), account=True, unclear=""):
        self.trust_local, self.challenges, self.account, self.unclear = trust_local, list(challenges), account, unclear
        self.requests, self.ran, self.answers = [], [], []
        fake = self

        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"
            authorized = False

            def log_message(self, *_args):
                pass

            def do_GET(self):
                self.handle_command(urllib.parse.parse_qs(urllib.parse.urlsplit(self.path).query).get("command", ["{}"])[0])

            def do_POST(self):
                body = self.rfile.read(int(self.headers.get("Content-Length", 0))).decode()
                if self.headers.get("Content-Type") != "application/json":
                    body = urllib.parse.parse_qs(body).get("command", ["{}"])[0]
                self.handle_command(body)

            def handle_command(self, text):
                request = json.loads(text)
                fake.requests.append(json.loads(text))
                challenge = fake.challenges.pop(0) if len(fake.challenges) > 1 else fake.challenges[0]
                login = request.pop("authorize", {})
                fake.answers.append(login.get("password", ""))
                if fake.trust_local or (fake.account and login.get("username") == USERNAME and login.get("password") == answer(challenge)):
                    self.authorized = True
                if not self.authorized:
                    reply = {"status": "CHALL", "challenge": challenge} if fake.account else {"status": "NOACC"}
                    return self.reply(json.dumps({"authorize": reply}))
                response = {"authorize": {"status": "OK"}}
                if request:
                    fake.ran.append(request)
                    if fake.unclear == "close":
                        self.close_connection = True
                        return None
                    if fake.unclear == "status":
                        return self.reply("{}", 500)
                    if fake.unclear == "text":
                        return self.reply("not JSON")
                    if fake.unclear == "unknown":
                        return self.reply('{"authorize":{"status":"ELSE"}}')
                    if fake.unclear == "missing":
                        return self.reply('{"active_streams":{}}')
                if "active_streams" in request:
                    response["active_streams"] = {"live+made-up": {
                        "pid": 7, "lastms": 1000, "inputs": 1,
                        "health": {"video": {"codec": "H264", "width": 1152, "height": 648}}}}
                if "bandwidth" in request:
                    response["bandwidth"] = {"limit": 250000000}
                if "clients" in request:
                    response["clients"] = {"fields": ["stream", "sessid", "tags"], "data": [["live+made-up", "viewer", []]]}
                return self.reply(json.dumps(response))

            def reply(self, body, status=200):
                self.send_response(status)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body.encode())

        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.server.daemon_threads = True
        self.address = "127.0.0.1:%d" % self.server.server_address[1]
        threading.Thread(target=self.server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True).start()

    def close(self):
        self.server.shutdown()
        self.server.server_close()


class MistTestCase(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.work = pathlib.Path(work.name)
        self.leaks = []
        (self.work / "docker").write_text(FAKE_DOCKER)
        (self.work / "docker").chmod(0o755)

    def mist(self, **options):
        fake = FakeMist(**options)
        self.addCleanup(fake.close)
        return fake

    def run_with(self, mist, arguments, password=PASSWORD, env=None):
        environment = dict(
            os.environ, PATH="%s:%s" % (self.work, os.environ["PATH"]), FAKE_MIST=mist.address,
            FAKE_DOCKER_LOG=str(self.work / "docker.log"),
            FAKE_EDGE_ENV=json.dumps(["MIST_API_USERNAME=" + USERNAME, "MIST_API_PASSWORD=" + password] if env is None else env))
        log = self.work / "docker.log"
        log.write_text("")
        result = subprocess.run(arguments, env=environment, cwd=REPO, capture_output=True, text=True, timeout=30, check=False)
        # Every password and answer a login could use, as sent or escaped.
        secrets = {password, hashlib.md5(password.encode()).hexdigest()}
        secrets.update(filter(None, mist.answers))
        shown = result.stdout + result.stderr + log.read_text()
        if any(secret in shown or json.dumps(secret)[1:-1] in shown for secret in secrets):
            self.leaks.append(arguments[-1][-60:])
        return result

    def tearDown(self):
        self.assertEqual(self.leaks, [], "a credential reached the output or a process argument")

    def api(self, mist, command, **options):
        return self.run_with(mist, [sys.executable, str(HERE / "mist_api.py"), "edge-container", json.dumps(command)], **options)


class MistAPITest(MistTestCase):
    command = {"bandwidth": {}, "quoted": "it's \"here\" & + %"}

    def test_command_carries_its_login(self):
        mist = self.mist()
        result = self.api(mist, self.command)
        self.assertEqual((result.returncode, mist.ran), (0, [self.command]), result.stderr)
        self.assertEqual(json.loads(result.stdout)["bandwidth"], {"limit": 250000000})

    def test_changed_challenge_is_answered(self):
        for challenges in (("one", "two"), ("one", "two", "three")):
            with self.subTest(challenges=challenges):
                mist = self.mist(challenges=challenges)
                result = self.api(mist, self.command)
                self.assertEqual((result.returncode, mist.ran), (0, [self.command]), result.stderr)

    def test_challenge_that_keeps_changing_is_bounded(self):
        mist = self.mist(challenges=[str(n) for n in range(50)])
        result = self.api(mist, self.command)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual((mist.ran, len(mist.requests), result.stdout), ([], 4, ""))

    def test_trusted_loopback_needs_no_challenge(self):
        mist = self.mist(trust_local=True)
        result = self.api(mist, self.command)
        self.assertEqual((result.returncode, mist.ran), (0, [self.command]), result.stderr)

    def test_refused_login_is_bounded_and_reported(self):
        mist = self.mist()
        result = self.api(mist, self.command, password="another made-up word")
        self.assertEqual((result.returncode, result.stdout, mist.ran), (2, "", []))
        self.assertLessEqual(len(mist.requests), 2)
        self.assertIn("refused the API login", result.stderr)

    def test_missing_account_is_reported_and_not_created(self):
        mist = self.mist(account=False)
        result = self.api(mist, self.command)
        self.assertEqual((result.returncode, result.stdout, len(mist.requests)), (2, "", 1))
        self.assertIn("no API account", result.stderr)
        self.assertNotIn("new_username", json.dumps(mist.requests))

    def test_edge_without_credentials_is_reported(self):
        mist = self.mist()
        result = self.api(mist, self.command, env=["NODE_ID=made-up"])
        self.assertEqual((result.returncode, result.stdout, mist.requests), (2, "", []))
        self.assertIn("no MIST_API_PASSWORD", result.stderr)

    def test_unclear_failure_is_not_resent(self):
        for unclear in ("close", "status", "text", "unknown", "missing"):
            for trust_local in (False, True):
                with self.subTest(unclear=unclear, trust_local=trust_local):
                    mist = self.mist(unclear=unclear, trust_local=trust_local)
                    result = self.api(mist, self.command)
                    self.assertEqual((result.returncode, result.stdout, mist.ran), (1, "", [self.command]))
                    self.assertNotIn("Traceback", result.stderr)


def functions(path, *names):
    text = (REPO / path).read_text()
    found = []
    for name in names:
        match = re.search(r"^%s\(\) (?:\{[^\n]*\}$|\{.*?^\}$)" % re.escape(name), text, re.M | re.S)
        if match:
            found.append(match.group(0))
    return "\n".join(found)


class CallerTest(MistTestCase):
    """The callers' own functions, taken from the scripts."""

    def scenario(self, mist, name, names, call, **options):
        script = "\n".join((
            "set -uo pipefail", 'STACK_LIB_DIR=%s' % HERE, "container_of() { echo edge-container; }",
            'stack_exec() { shift; docker exec edge-container "$@"; }',
            functions("scripts/stack/lib.sh", "mist_api"),
            "edge=edge-container mist_password=unused-made-up INTERNAL=made-up SOURCE_SIZE=1152x648",
            functions("scripts/stack/scenarios/" + name, *names), call))
        return self.run_with(mist, ["bash", "-c", script], **options)

    def two_cell(self, mist, call, **options):
        script = "\n".join((
            "set -euo pipefail", 'repo_root=%s' % REPO,
            functions("scripts/verify-two-cell-media.sh", "compose", "fail", "mist_a_api", "mist_a_idle", "mist_a_buffer"), call))
        return self.run_with(mist, ["bash", "-c", script], **options)

    def test_audience_census(self):
        mist = self.mist()
        arguments = [sys.executable, str(HERE / "node_audience.py"), "edge-container"]
        result = self.run_with(mist, arguments)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout), {"audience": 1, "streams": {"made-up": 1}})
        result = self.run_with(self.mist(), arguments, password="another made-up word")
        self.assertEqual((result.returncode, result.stdout), (1, ""))
        self.assertIn("refused the API login", result.stderr)

    def test_scenarios_read_mist_with_a_login(self):
        for name, names, call, expected in (
                ("70-node-capacity.sh", ["mist_budget", "mist_matches"], "mist_matches 250000000 && mist_budget", "250000000"),
                ("84-live-multitrack-retention.sh", ["live_tracks"], "live_tracks", "648 0"),
                ("91-restream-original-video.sh", ["received", "gets_original"], "gets_original AUTO made-up && received made-up", "1152x648")):
            for trust_local in (False, True):
                with self.subTest(scenario=name, trust_local=trust_local):
                    result = self.scenario(self.mist(trust_local=trust_local), name, names, call)
                    self.assertEqual((result.returncode, result.stdout.strip()), (0, expected), result.stderr)

    def test_scenarios_report_a_refused_login(self):
        for name, names, call in (
                ("70-node-capacity.sh", ["mist_budget", "mist_matches"], "mist_matches 250000000"),
                ("84-live-multitrack-retention.sh", ["live_tracks", "rung_of", "track_ladder"], "track_ladder"),
                ("91-restream-original-video.sh", ["received", "gets_original"], "gets_original AUTO made-up")):
            with self.subTest(scenario=name):
                result = self.scenario(self.mist(), name, names, call, password="another made-up word")
                # eventually ends a wait at once on 2.
                self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
                self.assertIn("refused the API login", result.stderr)

    def test_two_cell_reads_mist_with_a_login(self):
        for trust_local in (False, True):
            with self.subTest(trust_local=trust_local):
                result = self.two_cell(self.mist(trust_local=trust_local), "mist_a_buffer")
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(json.loads(result.stdout)["live+made-up"]["pid"], 7)
                result = self.two_cell(self.mist(trust_local=trust_local), "if mist_a_idle; then echo idle; else echo busy; fi")
                self.assertEqual((result.returncode, result.stdout), (0, "busy\n"), result.stderr)

    def test_two_cell_ends_on_a_refused_login(self):
        for call in ("if mist_a_idle; then echo idle; else echo busy; fi", 'buffer="$(mist_a_buffer)"; echo "read $buffer"'):
            with self.subTest(call=call):
                result = self.two_cell(self.mist(), call, password="another made-up word")
                self.assertEqual((result.returncode, result.stdout), (1, ""))
                self.assertIn("refused the API login", result.stderr)
                self.assertIn("[two-cell] FAIL", result.stderr)

    def test_two_cell_unclear_failure_is_not_idle(self):
        result = self.two_cell(self.mist(unclear="missing"), "if mist_a_idle; then echo idle; else echo busy; fi")
        self.assertEqual((result.returncode, result.stdout), (0, "busy\n"), result.stderr)


class AllowedCommandsTest(unittest.TestCase):
    def setting(self, compose, variable):
        services, service = {}, ""
        for line in (REPO / compose).read_text().splitlines():
            name = re.fullmatch(r"  ([a-z0-9-]+):", line)
            if name:
                service = name.group(1)
            value = re.fullmatch(r"\s+" + variable + r": (\S+)", line)
            if value:
                services[service] = value.group(1)
        return services

    def allowed(self, compose):
        return {service: value.split(",") for service, value in self.setting(compose, "MIST_ALLOWED_COMMANDS").items()}

    def test_stack_edges_require_the_configured_command_sandbox(self):
        # Their curl source reads from the runner, so only the network is
        # allowed; an edge that cannot apply the sandbox must refuse it.
        edges = {"edge", "edge-b"}
        self.assertEqual(self.setting("docker-compose.stack.yml", "MIST_CONFIGURED_SANDBOX"), dict.fromkeys(edges, "required"))
        self.assertEqual(self.setting("docker-compose.stack.yml", "MIST_CONFIGURED_NET"), dict.fromkeys(edges, "any"))
        for variable in ("MIST_CONFIGURED_READ_PATHS", "MIST_CONFIGURED_WRITE_PATHS", "MIST_CONFIGURED_DEVICES"):
            self.assertEqual(self.setting("docker-compose.stack.yml", variable), {}, variable)

    def test_stack_edges_allow_the_programs_scenarios_configure(self):
        programs = {"ffmpeg"}
        for scenario in (HERE / "scenarios").glob("*.sh"):
            programs.update(re.findall(r"source: '(?:ts|mkv|h264)-exec:(\S+)", scenario.read_text()))
        self.assertIn("curl", programs)
        allowed = self.allowed("docker-compose.stack.yml")
        self.assertEqual(set(allowed), {"edge", "edge-b"})
        for service, names in allowed.items():
            self.assertEqual(sorted(names), sorted(programs), service)

    def test_shared_compose_allows_no_extra_program(self):
        self.assertEqual(self.allowed("docker-compose.yml"), {})


if __name__ == "__main__":
    unittest.main()
