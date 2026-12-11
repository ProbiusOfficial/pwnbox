#!/usr/bin/env python3
"""Derive and validate Go/Wails versions from the repository go.mod files."""

import argparse
import os
import re
import subprocess
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def go_mod_versions(path):
    values = {"go": "", "toolchain": "", "wails": ""}
    with open(path, "r", encoding="utf-8") as stream:
        for raw_line in stream:
            line = raw_line.split("//", 1)[0].strip()
            match = re.match(r"^go\s+([0-9]+(?:\.[0-9]+){1,2})$", line)
            if match:
                values["go"] = match.group(1)
                continue
            match = re.match(r"^toolchain\s+go([0-9]+(?:\.[0-9]+){1,2})$", line)
            if match:
                values["toolchain"] = match.group(1)
                continue
            match = re.match(
                r"^(?:require\s+)?github\.com/wailsapp/wails/v2\s+v([0-9]+\.[0-9]+\.[0-9]+)$",
                line,
            )
            if match:
                values["wails"] = match.group(1)
    if not values["go"]:
        raise ValueError("go.mod 缺少 go 版本: " + path)
    return values


def expected_go_version(module=None):
    module = module or ""
    paths = ([os.path.join(ROOT, module, "go.mod")] if module else
             [os.path.join(ROOT, "app", "go.mod"),
              os.path.join(ROOT, "runtime", "go.mod"),
              os.path.join(ROOT, "runtime", "guest-agent", "go.mod")])
    versions = []
    for path in paths:
        parsed = go_mod_versions(path)
        versions.append(parsed["toolchain"] or parsed["go"])
    if len(set(versions)) != 1:
        raise ValueError("app/runtime/guest-agent go.mod 的 Go toolchain 版本不一致")
    return versions[0]


def expected_wails_version():
    parsed = go_mod_versions(os.path.join(ROOT, "app", "go.mod"))
    if not parsed["wails"]:
        raise ValueError("app/go.mod 缺少 github.com/wailsapp/wails/v2 版本")
    return parsed["wails"]


def _version_token(output, pattern, label):
    match = re.search(pattern, output)
    if not match:
        raise ValueError("{} 版本输出无法解析: {}".format(label, output.strip()))
    return match.group(1)


def _numeric_version(value):
    return tuple(int(part) for part in value.split("."))


def validate_go(binary="go", module=None):
    expected = expected_go_version(module)
    result = subprocess.run(
        [binary, "env", "GOVERSION"],
        cwd=os.path.join(ROOT, module or "app"),
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        check=False,
    )
    if result.returncode != 0:
        raise ValueError("无法执行 {} env GOVERSION: {}".format(binary, result.stdout.strip()))
    actual = _version_token(result.stdout, r"go([0-9]+(?:\.[0-9]+){1,2})", "Go")
    if _numeric_version(actual) != _numeric_version(expected):
        raise ValueError("Go toolchain 必须精确为 go{}（go.mod），当前 go{}".format(
            expected, actual
        ))
    return expected


def validate_wails(binary="wails"):
    expected = expected_wails_version()
    result = subprocess.run(
        [binary, "version"],
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        check=False,
    )
    if result.returncode != 0:
        raise ValueError("无法执行 {} version: {}".format(binary, result.stdout.strip()))
    actual = _version_token(
        result.stdout,
        r"v?([0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z.-]+)?)",
        "Wails",
    )
    if actual != expected:
        raise ValueError("Wails CLI 必须为 v{}（app/go.mod），当前 v{}".format(
            expected, actual
        ))
    return expected


def main():
    parser = argparse.ArgumentParser()
    subparsers = parser.add_subparsers(dest="command", required=True)
    for name in ("go-version", "check-go"):
        child = subparsers.add_parser(name)
        child.add_argument(
            "--module", choices=("app", "runtime", "runtime/guest-agent"), default=""
        )
        if name == "check-go":
            child.add_argument("--binary", default="go")
    for name in ("wails-version", "check-wails"):
        child = subparsers.add_parser(name)
        if name == "check-wails":
            child.add_argument("--binary", default="wails")
    args = parser.parse_args()
    try:
        if args.command == "go-version":
            print(expected_go_version(args.module))
        elif args.command == "check-go":
            print(validate_go(args.binary, args.module or None))
        elif args.command == "wails-version":
            print(expected_wails_version())
        else:
            print(validate_wails(args.binary))
    except (OSError, ValueError) as exc:
        sys.exit(str(exc))


if __name__ == "__main__":
    main()
