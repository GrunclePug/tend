#!/usr/bin/env bash
# Smoke-test a static tend binary on Debian 13, Ubuntu 24.04, and Ubuntu 26.04
# containers, including visudo validation and sudo -n exec-system -op probe
# (covering Ubuntu 26.04's sudo-rs).
set -euo pipefail

BIN="${1:-bin/tend}"
if [[ ! -x "$BIN" ]]; then
  echo "usage: $0 <path-to-static-tend-binary>" >&2
  exit 1
fi
BIN="$(realpath "$BIN")"

IMAGES=(
  "debian:13"
  "ubuntu:24.04"
  "ubuntu:26.04"
)

for img in "${IMAGES[@]}"; do
  echo "==> Smoke testing $img"
  docker run --rm -v "${BIN}:/tmp/tend-bin:ro" "$img" bash -euo pipefail -c '
    export DEBIAN_FRONTEND=noninteractive
    apt-get update -qq
    apt-get install -y -qq --no-install-recommends sudo git ca-certificates >/dev/null

    install -m 0755 -o root -g root /tmp/tend-bin /usr/local/bin/tend
    useradd -m -s /bin/bash tester

    cat >/etc/sudoers.d/tend <<EOF
tester ALL=(root) NOPASSWD: /usr/local/bin/tend exec-system -proto 1 -op probe
tester ALL=(root) NOPASSWD: /usr/local/bin/tend exec-system -proto 1 -op apt-upgrade
EOF
    chmod 0440 /etc/sudoers.d/tend
    visudo -cf /etc/sudoers.d/tend

    # Verify probe succeeds passwordlessly as non-root user.
    su - tester -c "sudo -n /usr/local/bin/tend exec-system -proto 1 -op probe" | grep -qx "ok"

    # Verify unauthorized op is rejected by sudoers.
    if su - tester -c "sudo -n /usr/local/bin/tend exec-system -proto 1 -op pacman-upgrade" 2>/dev/null; then
      echo "ERROR: unauthorized op was allowed!" >&2
      exit 1
    fi

    # Verify tend check --probe-sudo --json works cleanly (zero-config default).
    out=$(su - tester -c "/usr/local/bin/tend check --probe-sudo --json")
    echo "$out" | grep -q "\"schema_version\": 2"
    echo "$out" | grep -q "\"tend_bin\": \"/usr/local/bin/tend\""
    echo "$out" | grep -q "\"os_backend\": \"apt\""
    echo "$out" | grep -q "\"sudo_ready\": true"
    echo "OK: '"$img"'"
  '
done
