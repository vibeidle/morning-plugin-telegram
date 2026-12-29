#!/usr/bin/env python3
"""Unit tests for scripts/update-manifest.py."""
import hashlib
import importlib.util
import io
import json
import pathlib
import subprocess
import sys
import tarfile
import tempfile
import unittest

SCRIPT_PATH = pathlib.Path(__file__).resolve().parent / "update-manifest.py"
SPEC = importlib.util.spec_from_file_location("update_manifest", SCRIPT_PATH)
assert SPEC and SPEC.loader
MOD = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(MOD)


def make_engine_release(
    ver: str,
    *,
    draft: bool = False,
    prerelease: bool = False,
    published_at: str = "2026-12-28T00:00:00Z",
    omit_platform: str | None = None,
    omit_checksums: bool = False,
    omit_checksum_for: str | None = None,
    tag_name: str | None = None,
) -> dict:
    tag = tag_name or f"engine/v{ver}"
    assets = []
    checksum_lines = []
    for platform, ext in MOD.REQUIRED_PLATFORMS:
        fname = MOD.expected_asset_name(ver, platform, ext)
        sha = hashlib.sha256(f"{ver}:{platform}".encode("utf-8")).hexdigest()
        if platform != omit_platform:
            assets.append(
                {
                    "name": fname,
                    "size": 1024,
                    "browser_download_url": f"https://github.com/vibeidle/morning-plugin-telegram/releases/download/{tag}/{fname}",
                }
            )
        if platform != omit_checksum_for:
            checksum_lines.append(f"{sha}  {fname}")
    rel = {
        "tag_name": tag,
        "draft": draft,
        "prerelease": prerelease,
        "published_at": published_at,
        "body": f"Release notes for v{ver}",
        "assets": assets,
    }
    if not omit_checksums:
        rel["checksums"] = "\n".join(checksum_lines) + "\n"
    return rel


class UpdateManifestTest(unittest.TestCase):
    def test_pack_plugin_deterministic_and_excludes_junk(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            pdir = root / "plugin"
            (pdir / "functions").mkdir(parents=True)
            (pdir / "__tests__").mkdir(parents=True)
            (pdir / "node_modules" / "dep").mkdir(parents=True)

            (pdir / "plugin.json").write_text(
                json.dumps({"name": "telegram", "version": "0.1.0"}),
                encoding="utf-8",
            )
            (pdir / "README.md").write_text("# Telegram\n", encoding="utf-8")
            (pdir / ".DS_Store").write_bytes(b"junk")
            (pdir / "functions" / "server.js").write_text("export {};\n", encoding="utf-8")
            (pdir / "functions" / "plugin.test.mjs").write_text("// test\n", encoding="utf-8")
            (pdir / "functions" / "legacy.test.js").write_text("// test\n", encoding="utf-8")
            (pdir / "__tests__" / "helper.js").write_text("// helper\n", encoding="utf-8")
            (pdir / "node_modules" / "dep" / "index.js").write_text("// dep\n", encoding="utf-8")

            out1 = root / "morning-plugin-telegram-v0.1.0.tar.gz"
            out2 = root / "morning-plugin-telegram-v0.1.0-copy.tar.gz"

            res1 = subprocess.run(
                [
                    sys.executable,
                    str(SCRIPT_PATH),
                    "pack-plugin",
                    "--plugin-dir",
                    str(pdir),
                    "--out",
                    str(out1),
                    "--expect-version",
                    "v0.1.0",
                ],
                check=True,
                capture_output=True,
                text=True,
            )
            res2 = subprocess.run(
                [
                    sys.executable,
                    str(SCRIPT_PATH),
                    "pack-plugin",
                    "--plugin-dir",
                    str(pdir),
                    "--out",
                    str(out2),
                    "--expect-version",
                    "0.1.0",
                ],
                check=True,
                capture_output=True,
                text=True,
            )

            self.assertEqual(out1.read_bytes(), out2.read_bytes())
            meta = json.loads(res1.stdout)
            self.assertEqual(meta["name"], "telegram")
            self.assertEqual(meta["version"], "0.1.0")
            self.assertEqual(meta["fileCount"], 3)
            self.assertTrue(meta["integrity"].startswith("sha256-"))
            self.assertEqual(meta["sha256"], hashlib.sha256(out1.read_bytes()).hexdigest())
            self.assertEqual(json.loads(res2.stdout)["sha256"], meta["sha256"])

            with tarfile.open(out1, "r:gz") as tf:
                names = tf.getnames()
            self.assertEqual(names, ["README.md", "functions/server.js", "plugin.json"])

    def test_pack_plugin_version_mismatch_fails(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            pdir = root / "plugin"
            pdir.mkdir()
            (pdir / "plugin.json").write_text(
                json.dumps({"name": "telegram", "version": "0.1.0"}),
                encoding="utf-8",
            )
            res = subprocess.run(
                [
                    sys.executable,
                    str(SCRIPT_PATH),
                    "pack-plugin",
                    "--plugin-dir",
                    str(pdir),
                    "--out",
                    str(root / "out.tar.gz"),
                    "--expect-version",
                    "0.2.0",
                ],
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(res.returncode, 0)
            self.assertIn("does not match expected", res.stderr)

    def test_build_engine_manifest_keeps_latest_past_20_betas_and_skips_incomplete(self) -> None:
        releases = [
            # Non-engine and draft releases ignored silently
            make_engine_release("0.9.9", tag_name="v0.9.9"),
            make_engine_release("0.9.8", draft=True),
            # Incomplete releases skipped with warnings
            make_engine_release("0.1.1", omit_checksums=True),
            make_engine_release("0.1.2", omit_platform="windows/amd64"),
            make_engine_release("0.1.3", omit_checksum_for="linux/arm64"),
            # Stable latest release
            make_engine_release("0.1.0", published_at="2026-12-01T00:00:00Z"),
        ]
        # Add 25 newer beta releases so stable 0.1.0 falls outside top 20 by SemVer.
        for i in range(1, 26):
            releases.append(
                make_engine_release(
                    f"0.2.0-beta.{i}",
                    prerelease=True,
                    published_at=f"2026-12-{min(28, i):02d}T12:00:00Z",
                )
            )

        warnings = io.StringIO()
        manifest = MOD.build_engine_manifest_data(releases, stderr=warnings)

        self.assertEqual(manifest["schemaVersion"], 1)
        self.assertEqual(manifest["channels"]["latest"], "0.1.0")
        self.assertEqual(manifest["channels"]["beta"], "0.2.0-beta.25")
        # 20 newest betas + pinned stable 0.1.0 = 21 versions
        self.assertEqual(len(manifest["versions"]), 21)
        self.assertIn("0.1.0", manifest["versions"])
        self.assertIn("0.2.0-beta.25", manifest["versions"])
        self.assertNotIn("0.2.0-beta.1", manifest["versions"])
        self.assertNotIn("0.1.1", manifest["versions"])
        self.assertNotIn("0.1.2", manifest["versions"])
        self.assertNotIn("0.1.3", manifest["versions"])

        warn_text = warnings.getvalue()
        self.assertIn("engine/v0.1.1", warn_text)
        self.assertIn("engine/v0.1.2", warn_text)
        self.assertIn("engine/v0.1.3", warn_text)

    def test_build_engine_manifest_cli_stable_advances_both_channels(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            releases = [
                make_engine_release("0.1.0-beta.1", prerelease=True),
                make_engine_release("0.1.0"),
            ]
            in_path = root / "releases.json"
            out_path = root / "engine-manifest.json"
            in_path.write_text(json.dumps(releases), encoding="utf-8")

            subprocess.run(
                [
                    sys.executable,
                    str(SCRIPT_PATH),
                    "build-engine-manifest",
                    "--input-json",
                    str(in_path),
                    "--out",
                    str(out_path),
                ],
                check=True,
            )

            data = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertEqual(data["channels"], {"latest": "0.1.0", "beta": "0.1.0"})
            self.assertEqual(set(data["versions"].keys()), {"0.1.0", "0.1.0-beta.1"})
            self.assertEqual(len(data["versions"]["0.1.0"]["assets"]), 4)
            self.assertNotIn("darwin/amd64", data["versions"]["0.1.0"]["assets"])


if __name__ == "__main__":
    unittest.main()
