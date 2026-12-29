#!/usr/bin/env python3
"""Packaging and engine manifest builder for morning-plugin-telegram.

Subcommands:
  pack-plugin:          Deterministically pack plugin/ into a flat .tar.gz
                        (excluding *.test.mjs, *.test.js, __tests__, .DS_Store, node_modules)
                        and print JSON metadata including W3C SRI integrity.
  build-engine-manifest: Deterministically rebuild engine-manifest.json from all non-draft
                        engine/v* GitHub Releases and their checksums.txt files.
"""
import argparse
import base64
import datetime
import gzip
import hashlib
import io
import json
import os
import pathlib
import re
import sys
import tarfile
from urllib.parse import quote

MAX_VERSIONS = 20

REQUIRED_PLATFORMS = (
    ("darwin/arm64", "tar.gz"),
    ("darwin/amd64", "tar.gz"),
    ("linux/amd64", "tar.gz"),
    ("linux/arm64", "tar.gz"),
    ("windows/amd64", "zip"),
)

_SEMVER_RE = re.compile(
    r"^v?(?P<major>0|[1-9]\d*)\.(?P<minor>0|[1-9]\d*)\.(?P<patch>0|[1-9]\d*)"
    r"(?:-(?P<pre>[0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$"
)

_HEX64_RE = re.compile(r"^[0-9a-f]{64}$")

_EXCLUDED_DIRS = {"__tests__", "node_modules"}
_EXCLUDED_FILES = {".DS_Store"}


def _semver_key(ver: str) -> tuple:
    m = _SEMVER_RE.match((ver or "").strip())
    if not m:
        return (0, 0, 0, 0, ())
    major, minor, patch = int(m.group("major")), int(m.group("minor")), int(m.group("patch"))
    pre = m.group("pre")
    if not pre:
        return (major, minor, patch, 1, ())
    parts = tuple((0, int(p)) if p.isdigit() else (1, p) for p in pre.split("."))
    return (major, minor, patch, 0, parts)


def _is_valid_semver(ver: str) -> bool:
    return bool(_SEMVER_RE.match((ver or "").strip()))


def _is_prerelease_semver(ver: str) -> bool:
    m = _SEMVER_RE.match((ver or "").strip())
    return bool(m and m.group("pre"))


def utc_now_rfc3339() -> str:
    return datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def parse_checksums(text: str) -> dict[str, str]:
    """Parse standard sha256sum / checksums.txt content into {filename: lower_hex}."""
    out: dict[str, str] = {}
    if not isinstance(text, str):
        return out
    for raw_line in text.splitlines():
        line = raw_line.strip()
        if not line or line.startswith("#"):
            continue
        parts = line.split(None, 1)
        if len(parts) != 2:
            continue
        digest = parts[0].strip().lower()
        name = parts[1].strip()
        if name.startswith("*"):
            name = name[1:]
        if name.startswith("./"):
            name = name[2:]
        if _HEX64_RE.match(digest) and name:
            out[name] = digest
    return out


def expected_asset_name(ver: str, platform: str, ext: str) -> str:
    goos, goarch = platform.split("/", 1)
    return f"telegram-engine_{ver}_{goos}_{goarch}.{ext}"


def build_engine_manifest_data(
    releases: list[dict],
    repo: str = "vibeidle/morning-plugin-telegram",
    stderr=None,
) -> dict:
    """Deterministically build engine-manifest.json dict from GitHub release records."""
    err_out = stderr if stderr is not None else sys.stderr
    valid_entries: dict[str, tuple[bool, dict]] = {}

    for rel in releases:
        if not isinstance(rel, dict):
            continue
        if rel.get("draft"):
            continue
        tag = str(rel.get("tag_name") or "").strip()
        if not tag.startswith("engine/v"):
            continue
        ver = tag[len("engine/v"):]
        if not _is_valid_semver(ver):
            err_out.write(f"warning: skipping release {tag!r}: invalid SemVer\n")
            continue

        checksums_raw = rel.get("checksums")
        if not isinstance(checksums_raw, str) or not checksums_raw.strip():
            err_out.write(f"warning: skipping release {tag!r}: missing checksums.txt\n")
            continue
        checksums = parse_checksums(checksums_raw)
        if not checksums:
            err_out.write(f"warning: skipping release {tag!r}: empty or invalid checksums.txt\n")
            continue

        assets_by_name: dict[str, dict] = {}
        for asset in rel.get("assets") or []:
            if isinstance(asset, dict) and asset.get("name"):
                assets_by_name[str(asset["name"])] = asset

        platform_assets: dict[str, dict] = {}
        missing_reasons: list[str] = []
        for platform, ext in REQUIRED_PLATFORMS:
            fname = expected_asset_name(ver, platform, ext)
            asset_obj = assets_by_name.get(fname)
            sha = checksums.get(fname)
            if not asset_obj:
                missing_reasons.append(f"missing asset {fname}")
                continue
            if not sha or not _HEX64_RE.match(sha):
                missing_reasons.append(f"missing sha256 for {fname}")
                continue
            url = str(asset_obj.get("browser_download_url") or "").strip()
            if not url:
                url = f"https://github.com/{repo}/releases/download/{quote(tag, safe='')}/{quote(fname, safe='')}"
            size = int(asset_obj.get("size") or 0)
            entry_asset = {"url": url, "sha256": sha}
            if size > 0:
                entry_asset["size"] = size
            platform_assets[platform] = entry_asset

        if missing_reasons:
            err_out.write(
                f"warning: skipping incomplete release {tag!r}: {'; '.join(missing_reasons)}\n"
            )
            continue

        is_prerelease = bool(rel.get("prerelease")) or _is_prerelease_semver(ver)
        published_at = str(rel.get("published_at") or rel.get("created_at") or "").strip()
        changelog = str(rel.get("body") or f"telegram-engine v{ver}").strip()

        valid_entries[ver] = (
            is_prerelease,
            {
                "publishedAt": published_at,
                "changelog": changelog,
                "assets": platform_assets,
            },
        )

    if not valid_entries:
        raise ValueError("no valid engine/v* releases with complete 5-platform assets and checksums.txt")

    # Determine channels across all valid releases.
    channels: dict[str, str] = {}
    stable_versions = [v for v, (is_pre, _) in valid_entries.items() if not is_pre]
    all_versions = list(valid_entries.keys())

    if stable_versions:
        channels["latest"] = max(stable_versions, key=_semver_key)
    if all_versions:
        channels["beta"] = max(all_versions, key=_semver_key)

    # Order versions newest-first by SemVer (tie-breaking by publishedAt),
    # keeping MAX_VERSIONS plus any version referenced by channels.
    ordered = sorted(
        valid_entries.items(),
        key=lambda kv: (_semver_key(kv[0]), kv[1][1].get("publishedAt", "")),
        reverse=True,
    )
    pinned = set(channels.values())
    kept: dict[str, dict] = {}
    for ver, (_, entry) in ordered:
        if len(kept) < MAX_VERSIONS or ver in pinned:
            kept[ver] = entry

    return {
        "schemaVersion": 1,
        "channels": channels,
        "versions": kept,
    }


def cmd_build_engine_manifest(args: argparse.Namespace) -> None:
    input_path = pathlib.Path(args.input_json)
    releases = json.loads(input_path.read_text(encoding="utf-8"))
    if not isinstance(releases, list):
        sys.stderr.write("error: input JSON must be an array of release objects\n")
        sys.exit(1)

    try:
        manifest = build_engine_manifest_data(releases, repo=args.repo, stderr=sys.stderr)
    except ValueError as exc:
        sys.stderr.write(f"error: {exc}\n")
        sys.exit(1)

    out_path = pathlib.Path(args.out)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    out_path.write_text(
        json.dumps(manifest, indent=2, ensure_ascii=False) + "\n",
        encoding="utf-8",
    )


def cmd_pack_plugin(args: argparse.Namespace) -> None:
    plugin_dir = pathlib.Path(args.plugin_dir).resolve()
    manifest_json = json.loads((plugin_dir / "plugin.json").read_text(encoding="utf-8"))
    pkg_name = manifest_json.get("name", "")
    pkg_version = manifest_json.get("version", "")
    if not pkg_name or not pkg_version:
        sys.stderr.write("error: plugin.json missing name or version\n")
        sys.exit(1)
    if args.expect_version and pkg_version != args.expect_version.lstrip("v"):
        sys.stderr.write(
            f"error: plugin.json version {pkg_version!r} does not match expected {args.expect_version!r}\n"
        )
        sys.exit(1)

    out_path = pathlib.Path(args.out).resolve()
    out_path.parent.mkdir(parents=True, exist_ok=True)

    # Collect deterministic sorted file list, excluding tests, __tests__, .DS_Store, node_modules, and hidden junk.
    files = []
    for root, dirs, fnames in os.walk(plugin_dir):
        dirs[:] = sorted(
            d for d in dirs if not d.startswith(".") and d not in _EXCLUDED_DIRS
        )
        for fn in sorted(fnames):
            if (
                fn.startswith(".")
                or fn in _EXCLUDED_FILES
                or fn.endswith(".test.mjs")
                or fn.endswith(".test.js")
            ):
                continue
            full = pathlib.Path(root) / fn
            rel = full.relative_to(plugin_dir).as_posix()
            files.append((rel, full))
    files.sort(key=lambda item: item[0])

    buf = io.BytesIO()
    with gzip.GzipFile(filename="", mode="wb", fileobj=buf, mtime=0) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.PAX_FORMAT) as tf:
            for rel, full in files:
                raw = full.read_bytes()
                ti = tarfile.TarInfo(name=rel)
                ti.size = len(raw)
                ti.mtime = 0
                ti.uid = 0
                ti.gid = 0
                ti.uname = ""
                ti.gname = ""
                ti.mode = 0o644
                tf.addfile(ti, io.BytesIO(raw))

    archive_bytes = buf.getvalue()
    out_path.write_bytes(archive_bytes)

    digest_bytes = hashlib.sha256(archive_bytes).digest()
    sri = "sha256-" + base64.b64encode(digest_bytes).decode("ascii")
    sha_hex = digest_bytes.hex()

    print(
        json.dumps(
            {
                "name": pkg_name,
                "version": pkg_version,
                "archivePath": str(out_path),
                "size": len(archive_bytes),
                "sha256": sha_hex,
                "integrity": sri,
                "fileCount": len(files),
            },
            ensure_ascii=False,
        )
    )


def main() -> None:
    p = argparse.ArgumentParser()
    sub = p.add_subparsers(dest="cmd", required=True)

    pk = sub.add_parser("pack-plugin")
    pk.add_argument("--plugin-dir", required=True)
    pk.add_argument("--out", required=True)
    pk.add_argument("--expect-version", default="")
    pk.set_defaults(func=cmd_pack_plugin)

    be = sub.add_parser("build-engine-manifest")
    be.add_argument("--input-json", required=True)
    be.add_argument("--out", required=True)
    be.add_argument("--repo", default="vibeidle/morning-plugin-telegram")
    be.set_defaults(func=cmd_build_engine_manifest)

    args = p.parse_args()
    args.func(args)


if __name__ == "__main__":
    main()
