import ipaddress
import json
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[4] / "plugins/modules"))
import host_dns as dns


class LinkDNS(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.path = Path(tmp.name) / "95-frameworks-dns.conf"
        self.live = ["192.0.2.1"]
        self.want = ["9.9.9.9", "1.1.1.1"]
        self.fail_query = False
        for name, effect in [("run", self.run_command), ("profile", lambda link: self.path), ("probe", None)]:
            mock = patch.object(dns, name, side_effect=effect)
            setattr(self, name, mock.start())
            self.addCleanup(mock.stop)

    def run_command(self, cmd, action, *args):
        self.assertEqual(cmd, "resolvectl")
        if action == "query":
            self.assertIn("--cache=no", args)
            if self.fail_query:
                raise ValueError("lookup failed")
            return "OK"
        self.assertEqual((action, args[0]), ("dns", "eth0"))
        if len(args) > 1:
            self.live = list(args[1:])
        return "Link 2 (eth0): " + " ".join(self.live)

    def test_preview_apply_and_repair_runtime_only_drift(self):
        self.assertTrue(dns.configure("eth0", self.want, True)["changed"])
        self.assertFalse(self.path.exists())
        self.assertEqual(self.live, ["192.0.2.1"])
        self.assertTrue(dns.configure("eth0", self.want, False)["changed"])
        self.assertEqual(self.path.read_text(), "[Network]\nDNS=\nDNS=9.9.9.9\nDNS=1.1.1.1\n")
        self.assertFalse(dns.configure("eth0", self.want, False)["changed"])
        self.live = ["192.0.2.1"]
        self.assertTrue(dns.configure("eth0", self.want, False)["changed"])
        self.assertEqual(self.live, self.want)

    def test_failed_upstream_checks_every_server_without_writing(self):
        self.probe.side_effect = [TimeoutError("timeout"), None]
        with self.assertRaisesRegex(ValueError, "9.9.9.9"):
            dns.configure("eth0", self.want, False)
        self.assertEqual(self.probe.call_count, 2)
        self.assertFalse(self.path.exists())
        self.assertEqual(self.live, ["192.0.2.1"])

    def test_failed_resolved_query_restores_previous_link(self):
        self.fail_query = True
        with self.assertRaisesRegex(ValueError, "lookup failed"):
            dns.configure("eth0", self.want, False)
        self.assertFalse(self.path.exists())
        self.assertEqual(self.live, ["192.0.2.1"])


class Profile(unittest.TestCase):
    def test_shared_match_rejected(self):
        with patch.object(dns, "run", side_effect=["Network File: /etc/systemd/network/wired.network", "[Match]\nName=eth*\n"]):
            with self.assertRaisesRegex(ValueError, "must match only"):
                dns.profile("eth0")


class FleetDNS(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.path = Path(tmp.name) / "95-frameworks-dns.conf"
        self.servers = ["1.1.1.1", "8.8.8.8"]
        self.fallback = ["1.0.0.1", "8.8.4.4"]
        self.calls = []
        self.fail_lookup = False
        self.runtime = self.servers
        self.active_fallback = self.fallback
        self.extra_global = []
        for name, effect in [("run", self.command), ("probe", None)]:
            mock = patch.object(dns, name, side_effect=effect)
            setattr(self, name, mock.start())
            self.addCleanup(mock.stop)

    def command(self, *args):
        self.calls.append(args)
        if args[:2] == ("systemctl", "show"):
            return "active"
        if args[:2] == ("resolvectl", "query") and self.fail_lookup:
            raise ValueError("lookup failed")
        if args == ("resolvectl", "dns"):
            return "Global: 127.0.0.1 " + " ".join(self.runtime)
        if args[0] == "busctl":
            if args[-1] == "Domains":
                return json.dumps({"data": [[3, "internal", True], [0, ".", True]]})
            if args[-1] == "FallbackDNSEx":
                return json.dumps({"data": [[0, 2, list(ipaddress.ip_address(a).packed), 0, ""]
                                            for a in self.active_fallback]})
            self.assertEqual(args[-1], "DNSEx")
            data = [[1, 2, [127, 0, 0, 1], 0, ""]]
            for address in self.runtime + self.extra_global:
                data.append([0, 2, list(ipaddress.ip_address(address).packed), 0, ""])
            return json.dumps({"data": data})
        if args == ("systemctl", "restart", "systemd-resolved.service"):
            self.runtime = self.servers
            if self.path.exists() and "FallbackDNS=" in self.path.read_text():
                self.active_fallback = self.path.read_text().split("FallbackDNS=")[-1].splitlines()[0].split()
        if args == ("resolvectl", "domain", "wg0"):
            return "Link 3 (wg0): ~internal"
        if args == ("resolvectl", "default-route", "wg0"):
            return "Link 3 (wg0): no"
        if args == ("resolvectl", "dns", "wg0"):
            return "Link 3 (wg0): 127.0.0.1"
        return "OK"

    def apply(self, check=False):
        return dns.configure_global(self.path, self.servers, self.fallback, check)

    def test_managed_default_preserves_lan_and_removes_previous_root_route(self):
        self.apply()
        self.probe.side_effect = TimeoutError("public DNS blocked")

        def managed(check=False):
            return dns.configure_host("", self.servers, self.fallback, False, check)

        with patch.object(dns, "GLOBAL", self.path), patch.object(dns, "NETWORK", self.path.parent):
            self.assertTrue(managed(True)["changed"])
            self.assertIn("Domains=~.", self.path.read_text())
            self.assertTrue(managed()["changed"])
            self.assertEqual(self.path.read_text().splitlines(), [
                "[Resolve]", "FallbackDNS=", "FallbackDNS=1.1.1.1 8.8.8.8 1.0.0.1 8.8.4.4"])
            self.assertFalse(managed()["changed"])
            self.active_fallback = []
            self.assertTrue(managed()["changed"])
            self.assertFalse(managed()["changed"])

    def test_unreachable_default_route_restores_previous_policy(self):
        self.apply()
        previous = self.path.read_text()
        self.fail_lookup = True
        with patch.object(dns, "GLOBAL", self.path), patch.object(dns, "NETWORK", self.path.parent):
            with self.assertRaisesRegex(ValueError, "lookup failed"):
                dns.configure_host("", self.servers, self.fallback, False, False)
        self.assertEqual(self.path.read_text(), previous)
        self.assertEqual(self.active_fallback, self.fallback)

    def test_managed_link_retains_explicit_servers(self):
        prior = ["9.9.9.9", "1.1.1.1"]
        with patch.object(dns, "inherited_link", return_value=("eth0", prior)), \
                patch.object(dns, "configure_global") as apply:
            dns.configure_host("", self.servers, self.fallback, False, True)
            self.assertEqual(apply.call_args.args[1:5], (prior, [], True, "eth0"))

    def test_preview_apply_and_repeat(self):
        self.assertTrue(self.apply(True)["changed"])
        self.assertFalse(self.path.exists())
        self.assertFalse(self.calls)
        self.assertEqual(self.probe.call_count, 4)
        self.assertTrue(self.apply()["changed"])
        self.assertIn("DNS=1.1.1.1 8.8.8.8", self.path.read_text())
        self.assertIn("FallbackDNS=1.0.0.1 8.8.4.4", self.path.read_text())
        self.assertIn("Domains=~.", self.path.read_text())
        self.assertIn(("systemctl", "restart", "frameworks-privateer-resolved.service"), self.calls)
        self.assertIn(("resolvectl", "domain", "wg0"), self.calls)
        self.calls.clear()
        self.assertFalse(self.apply()["changed"])
        self.assertFalse(any("restart" in c for c in self.calls))

    def test_bad_fallback_does_not_change_config(self):
        self.probe.side_effect = [None, None, TimeoutError("timeout"), None]
        with self.assertRaisesRegex(ValueError, "1.0.0.1"):
            self.apply()
        self.assertFalse(self.calls)
        self.assertFalse(self.path.exists())

    def test_link_loopback_is_allowed_but_a_global_loopback_is_not(self):
        self.apply()
        self.extra_global = ["127.0.0.1"]
        self.assertTrue(self.apply(True)["changed"])

    def test_repair_runtime_drift_and_check_steady_state(self):
        self.apply()
        self.runtime = []
        self.assertTrue(self.apply(True)["changed"])
        self.assertTrue(self.apply()["changed"])
        self.fail_lookup = True
        with self.assertRaisesRegex(ValueError, "lookup failed"):
            self.apply()

    def test_prior_link_is_recognized_only_on_the_active_profile(self):
        directory = self.path.parent
        path = directory / "wired.network.d" / self.path.name
        path.parent.mkdir()
        path.write_text("[Network]\nDNS=\nDNS=9.9.9.9\nDNS=1.1.1.1\n")
        self.run.side_effect = lambda *args: "[Match]\nName=eth0\n"
        with patch.object(dns, "profile", return_value=path):
            self.assertEqual(dns.inherited_link(directory), ("eth0", ["9.9.9.9", "1.1.1.1"]))
        with patch.object(dns, "profile", return_value=self.path):
            with self.assertRaisesRegex(ValueError, "dedicated"):
                dns.inherited_link(directory)

    def test_link_failure_rolls_back_global_policy(self):
        self.path.write_text("original")
        with patch.object(dns, "GLOBAL", self.path), patch.object(dns, "NETWORK", self.path.parent), \
                patch.object(dns, "configure", side_effect=ValueError("failed link query")):
            with self.assertRaisesRegex(ValueError, "failed link query"):
                dns.configure_host("eth0", self.servers, [], True, False)
        self.assertEqual(self.path.read_text(), "original")
        self.assertEqual(self.calls.count(("systemctl", "restart", "systemd-resolved.service")), 2)

    def test_rollback_restores_existing_and_absent_files(self):
        self.fail_lookup = True
        for before in (None, "original"):
            if before is not None:
                self.path.write_text(before)
            self.calls.clear()
            with self.assertRaisesRegex(ValueError, "lookup failed"):
                self.apply()
            self.assertEqual(self.path.read_text() if self.path.exists() else None, before)
            self.assertEqual(self.calls.count(("systemctl", "restart", "systemd-resolved.service")), 2)

    def test_privateer_route_loss_rolls_back(self):
        self.run.side_effect = lambda *args: "yes" if args == ("resolvectl", "default-route", "wg0") else self.command(*args)
        with self.assertRaisesRegex(ValueError, "wg0"):
            self.apply()
        self.assertFalse(self.path.exists())


if __name__ == "__main__":
    unittest.main()
