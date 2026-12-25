#!/usr/bin/env python3
"""Build an NGN release candidate or write its binary provenance manifest."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile


ROOT = Path(__file__).resolve().parents[1]
VERSION = "0.6.0"
TAG = "ngn_candidate"


def asset(path):
    if not path.is_file() or path.stat().st_size == 0:
        raise ValueError(f"expected a nonempty input file: {path}")
    return path.resolve()


def build(args, net, profile):
    if args.out.resolve() in (net, profile):
        raise ValueError("output must differ from the input files")
    env = dict(os.environ, CGO_ENABLED="0", GOOS=args.goos, GOARCH="amd64", GOAMD64="v3",
               GOFLAGS="", GOEXPERIMENT="", GOWORK="off")
    args.out.parent.mkdir(parents=True, exist_ok=True)
    # Overlay the embed paths without writing generated files to the checkout.
    with tempfile.TemporaryDirectory(prefix="ngn-candidate-") as tmp:
        overlay = Path(tmp) / "overlay.json"
        assets = ROOT / "engine" / "candidate_assets"
        overlay.write_text(json.dumps({"Replace": {
            str(assets / "net.nnue"): str(net),
            str(assets / "profile.txt"): str(profile),
        }}))
        subprocess.run([
            args.go, "build", "-p", "2", "-trimpath", f"-buildvcs={'false' if args.no_vcs else 'true'}",
            f"-tags={TAG}", f"-overlay={overlay}", f"-ldflags=-X main.releaseVersion={VERSION}",
            "-o", str(args.out.resolve()), ".",
        ], cwd=ROOT, env=env, check=True)


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def binary_record(go, binary, goos, source, net, profile, output):
    version = subprocess.check_output([go, "version", "-m", str(binary)], text=True).splitlines()
    settings = dict(line.strip()[6:].split("=", 1) for line in version[1:]
                    if line.startswith("\tbuild\t") and "=" in line)
    expected = {
        "-tags": TAG, "-trimpath": "true", "CGO_ENABLED": "0", "GOARCH": "amd64",
        "GOOS": goos, "GOAMD64": "v3", "vcs.revision": source, "vcs.modified": "false",
    }
    for key, value in expected.items():
        if settings.get(key) != value:
            raise ValueError(f"{binary}: expected Go build setting {key}={value}")
    data = binary.read_bytes()
    if net not in data or profile not in data:
        raise ValueError(f"{binary}: embedded assets do not match NET and PROFILE")
    # Store the executable's basename in the version heading for a portable manifest.
    version[0] = binary.name + version[0].removeprefix(str(binary))
    return {
        "path": os.path.relpath(binary.resolve(), output.parent.resolve()),
        "binary_sha256": sha256(data),
        "go_version_m": "\n".join(version) + "\n",
    }


def manifest(args, net, profile):
    if args.out.resolve() in (net, profile, args.linux.resolve(), args.windows.resolve()):
        raise ValueError("manifest output must differ from the input files")
    source = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip()
    net, profile = net.read_bytes(), profile.read_bytes()
    record = {
        "source_commit": source,
        "net_sha256": sha256(net),
        "profile_sha256": sha256(profile),
        "binaries": {
            "linux-amd64": binary_record(args.go, args.linux, "linux", source, net, profile, args.out),
            "windows-amd64": binary_record(args.go, args.windows, "windows", source, net, profile, args.out),
        },
    }
    args.out.parent.mkdir(parents=True, exist_ok=True)
    args.out.write_text(json.dumps(record, indent=2) + "\n")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    build_args = commands.add_parser("build")
    build_args.add_argument("--goos", choices=("linux", "windows"), required=True)
    build_args.add_argument("--no-vcs", action="store_true",
                            help="leave the git revision out, so a checkout and a source export give the same bytes")
    manifest_args = commands.add_parser("manifest")
    manifest_args.add_argument("--linux", type=Path, required=True)
    manifest_args.add_argument("--windows", type=Path, required=True)
    for command in (build_args, manifest_args):
        command.add_argument("--go", default="go")
        command.add_argument("--net", type=Path, required=True)
        command.add_argument("--profile", type=Path, required=True)
        command.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()
    try:
        net, profile = asset(args.net), asset(args.profile)
        if args.out.is_dir():
            raise ValueError(f"expected an output file: {args.out}")
        if args.command == "build":
            build(args, net, profile)
        else:
            manifest(args, net, profile)
    except (OSError, ValueError, subprocess.CalledProcessError) as exc:
        parser.exit(1, f"candidate {args.command}: {exc}\n")


if __name__ == "__main__":
    main()
