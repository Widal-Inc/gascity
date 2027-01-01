"""Exercise setup without installing packages or contacting a provider."""

import importlib.util
from pathlib import Path
import subprocess
from types import SimpleNamespace
import unittest


spec = importlib.util.spec_from_file_location("setup", Path(__file__).with_name("worker_inference_setup.py"))
setup = importlib.util.module_from_spec(spec)
spec.loader.exec_module(setup)


class CodexSetupTest(unittest.TestCase):
    def install(self, present=True, force=False, version=None, parser_error=None):
        calls = []

        def run(argv, **kwargs):
            calls.append((argv, kwargs))
            if argv[0] == "codex" and parser_error:
                raise parser_error
            return subprocess.CompletedProcess(argv, 0, stdout="help", stderr="")

        binaries = iter(["/bin/codex"] if present and not force else
                        [None if not present else "/bin/codex", "/bin/codex"])
        env = {} if version is None else {"CODEX_CLI_VERSION": version}
        saved = setup.parse_args, setup.os, setup.shutil, setup.subprocess
        setup.parse_args = lambda: SimpleNamespace(command="install", profile="codex/tmux-cli", force=force)
        setup.os = SimpleNamespace(environ=env)
        setup.shutil = SimpleNamespace(which=lambda _: next(binaries))
        setup.subprocess = SimpleNamespace(**{**vars(subprocess), "run": run})
        try:
            result = setup.main()
        finally:
            setup.parse_args, setup.os, setup.shutil, setup.subprocess = saved
        return result, calls

    def assert_smoke(self, calls):
        forms = [
            ["codex", "--no-daemon", "--dangerously-bypass-approvals-and-sandbox", "--help"],
            ["codex", "resume", "conversation-key", "--no-daemon", "--dangerously-bypass-approvals-and-sandbox", "--help"],
            ["codex", "--no-daemon", "exec", "--help"],
        ]
        self.assertEqual([argv for argv, _ in calls], forms)
        for _, kwargs in calls:
            self.assertTrue(kwargs["check"])
            self.assertGreaterEqual(kwargs["timeout"], 10)

    def test_missing_installs_supported_pin_then_checks_parser(self):
        result, calls = self.install(present=False)
        self.assertEqual(result, 0)
        self.assertEqual(calls[0], (["npm", "install", "-g", "@openai/codex@0.174.0"], {"check": True}))
        self.assert_smoke(calls[1:])

    def test_existing_is_checked_without_installing(self):
        result, calls = self.install()
        self.assertEqual(result, 0)
        self.assert_smoke(calls)

    def test_force_reinstalls_and_checks(self):
        result, calls = self.install(force=True)
        self.assertEqual(result, 0)
        self.assertEqual(calls[0][0], ["npm", "install", "-g", "@openai/codex@0.174.0"])
        self.assert_smoke(calls[1:])

    def test_version_override_is_checked(self):
        result, calls = self.install(present=False, version="0.175.0")
        self.assertEqual(result, 0)
        self.assertEqual(calls[0][0][-1], "@openai/codex@0.175.0")
        self.assert_smoke(calls[1:])

    def test_incompatible_existing_binary_fails_with_upgrade_remedy(self):
        with self.assertRaisesRegex(SystemExit, "0.174.0.*--force"):
            self.install(parser_error=subprocess.CalledProcessError(2, ["codex"], stderr="unexpected argument '--no-daemon'"))

    def test_incompatible_override_fails(self):
        with self.assertRaisesRegex(SystemExit, "0.174.0.*--force"):
            self.install(present=False, version="0.125.0", parser_error=subprocess.CalledProcessError(2, ["codex"]))

    def test_wedged_parser_fails(self):
        with self.assertRaisesRegex(SystemExit, "Codex.*parser"):
            self.install(parser_error=subprocess.TimeoutExpired(["codex"], 15))


if __name__ == "__main__":
    unittest.main()
