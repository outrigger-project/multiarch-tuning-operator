#!/usr/bin/env python3
"""Validate both MTO image architectures with openshift/check-payload.

Usage: python3 hack/test_mto_fips.py IMAGE
Run in the check-payload tools image with registry credentials supplied through
REGISTRY_AUTH_FILE. Reports go to ARTIFACT_DIR (default: current directory).
This checks binary/image FIPS build properties, not formal certification or
active runtime crypto. No cluster is required.
"""
import argparse
import os
from pathlib import Path
import subprocess
import tempfile


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("image", help="MTO multi-architecture image pullspec")
    args = parser.parse_args()
    artifacts = Path(os.environ.get("ARTIFACT_DIR", ".")).resolve()
    artifacts.mkdir(parents=True, exist_ok=True)
    for arch in ("amd64", "arm64"):
        with tempfile.TemporaryDirectory(prefix=f"mto-fips-{arch}-") as directory:
            oci = str(Path(directory) / "image") + ":mto"
            bundle = Path(directory) / "bundle"
            subprocess.run([
                "skopeo", "--override-os", "linux", "--override-arch", arch,
                "copy", "--remove-signatures", "docker://" + args.image, "oci:" + oci,
            ], check=True)
            subprocess.run([
                "umoci", "raw", "unpack", "--rootless", "--image", oci, str(bundle),
            ], check=True)
            for binary in ("manager", "enoexec-daemon"):
                with (bundle / binary).open("rb") as executable:
                    if executable.read(4) != b"\x7fELF":
                        raise RuntimeError(f"{arch}: /{binary} is not an ELF executable")
            subprocess.run([
                "/check-payload", "scan", "local", "--fail-on-warnings",
                "--path", str(bundle),
                "--output-file", str(artifacts / f"mto-fips-{arch}.txt"),
            ], check=True)
            print(f"PASS: MTO {arch} FIPS image scan", flush=True)


if __name__ == "__main__":
    main()
