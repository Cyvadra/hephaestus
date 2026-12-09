#!/usr/bin/env python3
"""Isolated deployment regressions; no real PM2, builds, or network calls."""
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

SOURCE = Path(__file__).with_name("deploy.sh").read_text()


class DeployTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        (self.root / "bin").mkdir()
        (self.root / "scripts").mkdir()
        self.mock = self.root / "mock"
        self.mock.mkdir()
        self.env = dict(os.environ, PATH=f"{self.mock}:{os.environ['PATH']}", ROOT=str(self.root))
        self.command("pm2", '''echo "$*" >> "$ROOT/calls"
case "$1" in
 jlist) echo '[{"name":"hephaestus-api-blue","pm2_env":{"status":"online"}},{"name":"hephaestus-web","pm2_env":{"status":"online"}}]' ;;
 pid) cat "$ROOT/pid" ;;
esac
''')
        self.command("sleep", "exit 0\n")

    def command(self, name, body):
        path = self.mock / name
        path.write_text("#!/bin/bash\nset -eu\n" + body)
        path.chmod(0o755)

    def test_readiness_refreshes_restarted_pid(self):
        (self.root / "scripts/deploy.sh").write_text(SOURCE)
        (self.root / ".env").touch()
        (self.root / "pid").write_text("101\n")
        for name in ("go", "npm", "make", "nc"):
            self.command(name, "exit 0\n")
        # The first response belongs to the previous PM2 incarnation. The
        # second belongs to its replacement and must be the one accepted.
        self.command("curl", '''if [[ ! -e "$ROOT/restarted" ]]; then
 touch "$ROOT/restarted"; echo 202 > "$ROOT/pid"
 echo '{"pid":"101"}'
else
 echo second >> "$ROOT/health-calls"
 echo '{"pid":"202"}'
fi
''')
        result = subprocess.run(["bash", str(self.root / "scripts/deploy.sh")], env=self.env, capture_output=True, text=True, timeout=10)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue((self.root / "health-calls").exists(), "accepted stale readiness PID")
        self.assertEqual((self.root / "bin/active-slot").read_text().strip(), "blue")

    def watcher(self):
        return SOURCE.split("nohup bash -c '\n", 1)[1].split("\n\t' deploy-drain-watch", 1)[0]

    def test_watcher_guards_all_pid_branches(self):
        for pid in ("", "0", "202"):
            for guard in ("active", "deploying", "none"):
                with self.subTest(pid=pid, guard=guard):
                    (self.root / "pid").write_text(pid + "\n")
                    (self.root / "calls").write_text("")
                    (self.root / "bin/active-slot").write_text("blue" if guard == "active" else "green")
                    marker = self.root / "bin/deploying-blue"
                    marker.unlink(missing_ok=True)
                    if guard == "deploying":
                        marker.touch()
                    subprocess.run(["bash", "-c", self.watcher(), "watch", "hephaestus-api-blue", "101", "blue", str(self.root)], env=self.env, check=True, capture_output=True, timeout=5)
                    deleted = "delete hephaestus-api-blue" in (self.root / "calls").read_text()
                    self.assertEqual(deleted, guard == "none")

    def test_watcher_rechecks_ownership_after_shared_lock(self):
        import fcntl
        (self.root / "pid").write_text("0\n")
        (self.root / "bin/active-slot").write_text("green")
        with (self.root / "bin/deploy.lock").open("w") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            # Signal arrival at flock deterministically, rather than sleeping.
            self.command("flock", 'touch "$ROOT/waiting"\nexec /usr/bin/flock "$@"\n')
            process = subprocess.Popen(["bash", "-c", self.watcher(), "watch", "hephaestus-api-blue", "101", "blue", str(self.root)], env=self.env)
            try:
                import time
                deadline = time.monotonic() + 5
                while not (self.root / "waiting").exists():
                    if time.monotonic() > deadline:
                        self.fail("watcher did not reach shared lock")
                    time.sleep(0.01)
                (self.root / "bin/deploying-blue").touch()
                fcntl.flock(lock, fcntl.LOCK_UN)
                self.assertEqual(process.wait(timeout=5), 0)
            finally:
                if process.poll() is None:
                    process.kill()
                    process.wait()
        self.assertNotIn("delete", (self.root / "calls").read_text())
        self.assertIn("flock -x 9", SOURCE.split("old_slot=", 1)[0])
        self.assertIn('"$root" 9>&-', SOURCE, "watcher must not inherit deploy lock")


if __name__ == "__main__":
    unittest.main()
