#!/usr/bin/env bash
# Install the Vercel CLI from a checksum-pinned npm tarball. Used by
# secret-bearing deploy workflows so a mutable npm tag cannot change the
# code that sees VERCEL_TOKEN.
set -euo pipefail

VERSION="66.6.0"
TARBALL="https://registry.npmjs.org/vercel/-/vercel-${VERSION}.tgz"
SRI="sha512-3Dd3wPzYvcRoAqLTrqCH6I4geTBqmc+29kcdflcDmiDDmRtVZ2LZSPz6ym4U5Nh3NxCiDGZgCxn5HsGbkzSwuw=="

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl -fsSL "$TARBALL" -o "$tmp/vercel.tgz"
expected=$(printf '%s' "${SRI#sha512-}" | base64 -d | od -An -v -tx1 | tr -d ' \n')
actual=$(sha512sum "$tmp/vercel.tgz" | awk '{print $1}')
if [ "$actual" != "$expected" ]; then
  echo "Vercel CLI checksum mismatch" >&2
  exit 1
fi
npm install --global "$tmp/vercel.tgz"
vercel --version
