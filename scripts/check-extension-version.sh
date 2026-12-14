#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors
#
# Fails when vscode-extension/package.json's version differs from the
# gateway-connect Version constant: the two ship together.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
want=$(sed -n 's/^const Version = "\([^"]*\)".*/\1/p' "$root/gateway-connect/internal/version/version.go")
have=$(sed -n 's/^  "version": "\([^"]*\)".*/\1/p' "$root/vscode-extension/package.json")
if [ -z "$want" ] || [ -z "$have" ]; then
  echo "check-extension-version: could not read a version (gateway-connect='$want', extension='$have')" >&2
  exit 1
fi
if [ "$want" != "$have" ]; then
  echo "check-extension-version: extension $have != gateway-connect $want" >&2
  exit 1
fi
echo "extension version $have matches gateway-connect"
