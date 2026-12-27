#!/usr/bin/env python3
"""Verify that a staged Mist tree loads its bundled libraries without a loader path."""
import os
import pathlib
import platform
import shutil
import subprocess
import tarfile
import tempfile
import textwrap
import unittest

SCRIPT = pathlib.Path(__file__).with_name("stage-mist-tree.sh")

# Stand-ins for patchelf and ldd that run anywhere. A fake binary is a text file
# naming the libraries it needs; patchelf appends its DT_RPATH to it, and ldd
# resolves each library the way the loader does: DT_RPATH, LD_LIBRARY_PATH, then
# the host's system directory.
FAKE_PATCHELF = """#!/usr/bin/env python3
import sys
args = sys.argv[1:]
path = args[-1]
data = open(path).read()
if not data.startswith("FAKEELF"):
    sys.exit("not an ELF executable")
if "--print-rpath" in args:
    sys.exit(0)
rpath = args[args.index("--set-rpath") + 1]
open(path, "w").write("\\n".join(l for l in data.splitlines() if not l.startswith("rpath=")) + "\\nrpath=" + rpath + "\\n")
"""

FAKE_LDD = """#!/usr/bin/env python3
import os, sys
SYSTEM = {system!r}
path = sys.argv[1]
data = open(path).read()
if not data.startswith("FAKEELF"):
    print("\\tnot a dynamic executable")
    sys.exit(1)
needs, rpath = [], []
for line in data.splitlines():
    if line.startswith("needs="):
        needs = line[6:].split(",")
    if line.startswith("rpath="):
        rpath = [d.replace("$ORIGIN", os.path.dirname(os.path.abspath(path))) for d in line[6:].split(":")]
dirs = rpath + [d for d in os.environ.get("LD_LIBRARY_PATH", "").split(":") if d] + [SYSTEM]
for name in needs:
    found = next((os.path.join(d, name) for d in dirs if os.path.exists(os.path.join(d, name))), None)
    print("\\t%s => %s" % (name, os.path.normpath(found) + " (0x1)" if found else "not found"))
"""


def resolved(ldd, binary):
    """Map each library of binary to the path ldd resolves it to, with no loader path set."""
    env = {"PATH": os.environ["PATH"]}
    out = subprocess.run([str(ldd), str(binary)], capture_output=True, text=True, env=env).stdout
    result = {}
    for line in out.splitlines():
        name, _, where = line.strip().partition(" => ")
        result[name] = where.split(" (")[0]
    return result


class StageMistTree(unittest.TestCase):
    def setUp(self):
        self.root = pathlib.Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.root)
        self.system = self.root / "system"
        self.system.mkdir()
        (self.system / "libSvtAv1Enc.so.1").write_text("lib")
        self.tools = self.root / "tools"
        self.tools.mkdir()
        for name, body in (("patchelf", FAKE_PATCHELF), ("ldd", FAKE_LDD.format(system=str(self.system)))):
            (self.tools / name).write_text(body)
            (self.tools / name).chmod(0o755)
        self.prefix = self.root / "prefix"
        (self.prefix / "bin").mkdir(parents=True)

    def binary(self, name, needs):
        path = self.prefix / "bin" / name
        path.write_text("FAKEELF\nneeds=" + ",".join(needs) + "\n")
        path.chmod(0o755)

    def stage(self):
        out = self.root / "mist.tar.gz"
        env = dict(os.environ, PATH=str(self.tools) + os.pathsep + os.environ["PATH"])
        result = subprocess.run(["sh", str(SCRIPT), str(self.prefix), str(out)], capture_output=True, text=True, env=env)
        return result, out

    def unpack(self, out):
        tree = self.root / "tree"
        with tarfile.open(out) as archive:
            if hasattr(tarfile, "data_filter"):
                archive.extractall(tree, filter="data")
            else:
                archive.extractall(tree)
        return tree

    def test_every_binary_loads_its_bundled_libraries_without_a_loader_path(self):
        self.binary("MistProcThumbs", ["libSvtAv1Enc.so.1"])
        result, out = self.stage()
        self.assertEqual(result.returncode, 0, result.stderr)
        tree = self.unpack(out)
        where = resolved(self.tools / "ldd", tree / "bin" / "MistProcThumbs")
        self.assertEqual(
            where.get("libSvtAv1Enc.so.1"),
            str(tree / "lib" / "libSvtAv1Enc.so.1"),
            "MistProcThumbs must load libSvtAv1Enc.so.1 from the tree's lib/, not the build host",
        )

    def test_staging_refuses_a_binary_whose_library_it_cannot_bundle(self):
        self.binary("MistProcAV", ["libSvtAv1Enc.so.1", "libgone.so.2"])
        result, _ = self.stage()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("MistProcAV", result.stderr)
        self.assertIn("libgone.so.2", result.stderr)

    def test_every_user_can_enter_the_unpacked_tree(self):
        self.binary("MistController", ["libSvtAv1Enc.so.1"])
        (self.prefix / "bin").chmod(0o700)
        result, out = self.stage()
        self.assertEqual(result.returncode, 0, result.stderr)
        with tarfile.open(out) as archive:
            modes = {m.name: oct(m.mode & 0o777) for m in archive.getmembers() if m.isdir()}
        self.assertEqual(modes, {".": "0o755", "./bin": "0o755", "./lib": "0o755", "./share": "0o755"})

    @unittest.skipUnless(
        platform.system() == "Linux" and shutil.which("cc") and shutil.which("patchelf"),
        "needs a Linux C compiler and patchelf",
    )
    def test_a_real_binary_starts_without_a_loader_path_once_its_build_libraries_are_gone(self):
        build = self.root / "build"
        build.mkdir()
        (build / "probe.c").write_text("int probe(void) { return 0; }\n")
        (build / "main.c").write_text("int probe(void);\nint main(void) { return probe(); }\n")
        subprocess.run(["cc", "-shared", "-fPIC", "-o", str(build / "libprobe.so"), str(build / "probe.c")], check=True)
        subprocess.run(
            ["cc", "-o", str(self.prefix / "bin" / "MistProbe"), str(build / "main.c"), "-L" + str(build), "-lprobe"],
            check=True,
        )
        out = self.root / "mist.tar.gz"
        env = dict(os.environ, LD_LIBRARY_PATH=str(build))
        result = subprocess.run(["sh", str(SCRIPT), str(self.prefix), str(out)], capture_output=True, text=True, env=env)
        self.assertEqual(result.returncode, 0, result.stderr)
        shutil.rmtree(build)
        tree = self.unpack(out)
        run = subprocess.run([str(tree / "bin" / "MistProbe")], capture_output=True, text=True, env={})
        self.assertEqual(run.returncode, 0, run.stderr)


if __name__ == "__main__":
    unittest.main()
