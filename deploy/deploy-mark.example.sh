#!/bin/sh
# Example: record a deploy in TerseWatch at the end of a deploy script.
#
# deploy-mark appends one JSON line ({"ts","target","version","commit"}) to
# change.deploy_marker_file; it opens no network port. The running daemon
# tails that file and stores a "deploy" change event, which then shows up in
# alerts ("2h 전 terselog 배포 v1.4.2 (abc1234)") and in the AI input.
#
# The marker file lives in the data dir (owned by the tersewatch user, 0750),
# so run deploy-mark as that user. It also loads the config to check that the
# target name exists; -file <path> skips the config and writes there directly.
set -eu

TARGET=terselog                                   # a target name from config.yaml
VERSION=${VERSION:-$(git describe --tags --always)}
COMMIT=${COMMIT:-$(git rev-parse HEAD)}

# ... your deploy steps (docker compose pull && docker compose up -d, etc.) ...

sudo -u tersewatch /usr/local/bin/tersewatch deploy-mark \
  -config /etc/tersewatch/config.yaml \
  -target "$TARGET" -version "$VERSION" -commit "$COMMIT" \
  || echo "warning: tersewatch deploy-mark failed (deploy itself succeeded)" >&2
