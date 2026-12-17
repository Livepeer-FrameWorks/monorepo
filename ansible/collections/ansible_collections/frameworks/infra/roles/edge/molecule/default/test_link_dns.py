import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[4] / "plugins/modules"))
import edge_link_dns as dns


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


if __name__ == "__main__":
    unittest.main()
