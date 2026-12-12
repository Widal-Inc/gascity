import tempfile
import unittest
from pathlib import Path

import runner_policy


class RunnerPolicyTests(unittest.TestCase):
    def test_fork_linux_jobs_use_configured_build_runner(self) -> None:
        for event in ("push", "pull_request", "workflow_call", "workflow_dispatch"):
            with self.subTest(event=event):
                blacksmith, reason, runners = runner_policy.select_runners(
                    event, "contributor", set(), repository_owner_id="12345",
                    ci_runner="example-build", windows_runner="example-windows",
                    macos_runner="example-macos", trusted_source=True, force_blacksmith=True,
                )
                self.assertFalse(blacksmith)
                self.assertIn("self-hosted", reason)
                for size in (2, 8, 16, 32):
                    self.assertEqual(runners[f"runner_{size}vcpu"], "example-build")
                # Linux build runners cannot execute native platform checks.
                self.assertEqual(runners["runner_windows"], "example-windows")
                self.assertEqual(runners["runner_macos"], "example-macos")

    def test_fork_without_opt_in_keeps_existing_policy(self) -> None:
        blacksmith, _, runners = runner_policy.select_runners(
            "pull_request", "contributor", set(), repository_owner_id="12345",
        )
        self.assertTrue(blacksmith)
        self.assertEqual(runners, runner_policy.BLACKSMITH_RUNNERS)

    def test_external_source_uses_hosted_runners(self) -> None:
        _, _, runners = runner_policy.select_runners(
            "pull_request", "contributor", set(), repository_owner_id="12345",
            ci_runner="example-build", windows_runner="example-windows",
            macos_runner="example-macos", trusted_source=False,
        )
        self.assertEqual(runners, runner_policy.GITHUB_RUNNERS)
        for size in (2, 8, 16, 32):
            self.assertEqual(runners[f"runner_{size}vcpu"], "ubuntu-24.04")
        self.assertEqual(runners["runner_windows"], "windows-latest")
        self.assertEqual(runners["runner_macos"], "macos-15")

    def test_native_checks_use_standard_hosted_fallback(self) -> None:
        _, _, runners = runner_policy.select_runners(
            "push", "contributor", set(), repository_owner_id="12345",
            ci_runner="example-build", trusted_source=True,
        )
        self.assertEqual(runners["runner_windows"], "windows-latest")
        self.assertEqual(runners["runner_macos"], "macos-15")

    def test_canonical_repository_ignores_fork_runner_variable(self) -> None:
        blacksmith, _, runners = runner_policy.select_runners(
            "pull_request", "contributor", set(), repository_owner_id="255961667",
            ci_runner="example-build",
        )
        self.assertTrue(blacksmith)
        self.assertEqual(runners, runner_policy.BLACKSMITH_RUNNERS)

    def test_load_allowlist_ignores_comments_and_case_normalizes(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "allowlist.txt"
            path.write_text(
                "julianknutsen\n"
                "  Csells  # maintainer\n"
                "\n"
                "# comment\n",
                encoding="utf-8",
            )

            self.assertEqual(runner_policy.load_allowlist(path), {"julianknutsen", "csells"})

    def test_pull_request_from_allowlisted_author_uses_blacksmith(self) -> None:
        use_blacksmith, reason, runners = runner_policy.select_runners(
            "pull_request",
            "Quad341",
            {"quad341"},
        )

        self.assertTrue(use_blacksmith)
        self.assertIn("every event", reason)
        self.assertEqual(runners["runner_32vcpu"], "blacksmith-32vcpu-ubuntu-2404")
        self.assertEqual(runners["runner_macos"], "blacksmith-6vcpu-macos-15")
        self.assertEqual(runners["runner_windows"], "blacksmith-4vcpu-windows-2025")

    def test_push_uses_blacksmith(self) -> None:
        use_blacksmith, reason, runners = runner_policy.select_runners(
            "push",
            "julianknutsen",
            {"julianknutsen"},
            force_blacksmith=False,
        )

        self.assertTrue(use_blacksmith)
        self.assertIn("every event", reason)
        self.assertEqual(runners["runner_32vcpu"], "blacksmith-32vcpu-ubuntu-2404")

    def test_forced_workflow_call_uses_blacksmith(self) -> None:
        use_blacksmith, reason, runners = runner_policy.select_runners(
            "workflow_call",
            "",
            set(),
            force_blacksmith=True,
        )

        self.assertTrue(use_blacksmith)
        self.assertIn("every event", reason)
        self.assertEqual(runners["runner_16vcpu"], "blacksmith-16vcpu-ubuntu-2404")
        self.assertEqual(runners["runner_macos"], "blacksmith-6vcpu-macos-15")
        self.assertEqual(runners["runner_windows"], "blacksmith-4vcpu-windows-2025")

    def test_unlisted_pull_request_author_uses_blacksmith(self) -> None:
        use_blacksmith, reason, runners = runner_policy.select_runners(
            "pull_request",
            "external-contributor",
            {"julianknutsen"},
            force_blacksmith=False,
        )

        self.assertTrue(use_blacksmith)
        self.assertIn("every event", reason)
        self.assertEqual(runners["runner_macos"], "blacksmith-6vcpu-macos-15")
        self.assertEqual(runners["runner_windows"], "blacksmith-4vcpu-windows-2025")


if __name__ == "__main__":
    unittest.main()
