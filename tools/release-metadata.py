"""Validate a release tag and write its GitHub Release notes."""

import argparse
import re
from pathlib import Path


def check_versions(tag):
    import tomllib

    if not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", tag):
        raise SystemExit(f"Expected vX.Y.Z, got {tag!r}")

    props = Path("module/module.prop").read_text(encoding="utf-8")
    with Path("daemon/Cargo.toml").open("rb") as manifest:
        daemon = tomllib.load(manifest)["package"]["version"]
    server = []
    for source in Path("server/internal/server").glob("*.go"):
        if not source.name.endswith("_test.go"):
            server.extend(re.findall(
                r'^const[ \t]+Version[ \t]*=[ \t]*"([^"]+)"[ \t]*(?://.*)?$',
                source.read_text(encoding="utf-8"),
                re.MULTILINE,
            ))
    module = re.findall(r"^version=(.*)$", props, re.MULTILINE)
    if module != [tag] or daemon != tag[1:] or server != [tag[1:]]:
        raise SystemExit(f"Version mismatch: tag={tag}, module={module}, "
                         f"daemon={daemon}, server.Version={server}")


def release_notes(tag, fallback=None):
    changelog = Path("CHANGELOG.md")
    if fallback is None:
        fallback = f"发布 XPush {tag}。"
    if not changelog.is_file():
        return fallback

    title = re.compile(r"\[?v?" + re.escape(tag[1:]) + r"\]?(?=[ \t（(]|$)")
    lines = changelog.read_text(encoding="utf-8-sig").splitlines(keepends=True)
    start = None
    level = 0
    fence = ""
    for index, line in enumerate(lines):
        # Shell comments inside fenced examples can look like Markdown headings.
        marker = re.match(r"^ {0,3}(`{3,}|~{3,})(.*)$", line)
        if marker:
            if not fence:
                fence = marker[1]
            elif marker[1].startswith(fence) and not marker[2].strip():
                fence = ""
        if fence:
            continue
        heading = re.match(r"^ {0,3}(#{1,6})[ \t]+(.*)$", line)
        if heading:
            if start is not None and len(heading[1]) <= level:
                return "".join(lines[start:index]).strip() or fallback
            if start is None and title.match(heading[2]):
                start = index + 1
                level = len(heading[1])
    if start is None:
        return fallback
    return "".join(lines[start:]).strip() or fallback


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--module-notes", action="store_true",
                        help="Extract the module changelog without checking release versions")
    parser.add_argument("tag")
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    if args.module_notes:
        notes = release_notes(args.tag, fallback=f"XPush {args.tag}")
        args.output.write_bytes((notes + "\n").encode("utf-8"))
    else:
        check_versions(args.tag)
        args.output.write_text(release_notes(args.tag) + "\n", encoding="utf-8")
