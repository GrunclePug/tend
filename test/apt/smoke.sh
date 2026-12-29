#!/usr/bin/env bash
# Smoke-test a static tend binary on Debian 13, Ubuntu 24.04, and Ubuntu 26.04
# containers, including visudo validation, sudo -n exec-system -op probe
# (covering Ubuntu 26.04's sudo-rs), and apt-upgrade waiting for a busy apt.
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
    grep -q "\"schema_version\": 2" <<<"$out"
    grep -q "\"tend_bin\": \"/usr/local/bin/tend\"" <<<"$out"
    grep -q "\"os_backend\": \"apt\"" <<<"$out"
    grep -q "\"sudo_ready\": true" <<<"$out"

    # Verify apt-upgrade waits while another apt-get holds the package lists.
    # Everything is held back: this tests the wait, not an upgrade.
    upgrade="sudo -n /usr/local/bin/tend exec-system -proto 1 -op apt-upgrade"
    notice="tend: apt is busy, waiting for it to finish"
    dpkg-query -W -f "\${Package}\n" | xargs apt-mark hold >/dev/null
    # A hook that leaves a process behind must not keep apt-upgrade from ending.
    echo "APT::Update::Post-Invoke { \"sleep 300 &\"; };" >/etc/apt/apt.conf.d/99smoke
    apt-get update -qq -o "APT::Update::Pre-Invoke::=sleep 6" &
    sleep 2
    err=$(timeout 120 su - tester -c "$upgrade" 2>&1 >/dev/null) || { echo "$err" >&2; exit 1; }
    rm /etc/apt/apt.conf.d/99smoke
    wait
    grep -qx "$notice" <<<"$err"

    # Verify apt-upgrade waits for the lock on downloads, then upgrades. A local
    # package is the only source, so the mirrors cannot outlast the lock.
    rm -f /etc/apt/sources.list /etc/apt/sources.list.d/*
    mkdir -p /tmp/repo/smoke/DEBIAN
    for v in 1 2 3; do
      printf "Package: tend-smoke\nVersion: %s\nArchitecture: all\nMaintainer: none\nDescription: test\n" "$v" >/tmp/repo/smoke/DEBIAN/control
      dpkg-deb -b /tmp/repo/smoke "/tmp/repo/$v.deb" >/dev/null
    done
    dpkg -i /tmp/repo/1.deb >/dev/null
    publish() {
      {
        dpkg-deb -f "/tmp/repo/$1.deb"
        echo "Filename: ./$1.deb"
        echo "Size: $(stat -c %s "/tmp/repo/$1.deb")"
        echo "SHA256: $(sha256sum "/tmp/repo/$1.deb" | cut -d" " -f1)"
      } >/tmp/repo/Packages
    }
    publish 2
    echo "deb [trusted=yes] file:/tmp/repo ./" >/etc/apt/sources.list.d/smoke.list
    perl -MFcntl -e "open(F, q(>), q(/var/cache/apt/archives/lock)) or die; \$l = pack(q(s! s! x4 q q i x4), F_WRLCK, 0, 0, 0, 0); fcntl(F, F_SETLK, \$l) or die; sleep 10" &
    err=$(su - tester -c "$upgrade" 2>&1 >/dev/null) || { echo "$err" >&2; exit 1; }
    wait
    grep -qx "$notice" <<<"$err"
    dpkg-query -W -f "\${Version}" tend-smoke | grep -qx 2

    # Verify a broken package source fails with the message from apt, without waiting.
    echo "deb [trusted=yes] file:/nonexistent ./" >/etc/apt/sources.list.d/broken.list
    if err=$(su - tester -c "$upgrade" 2>&1 >/dev/null); then
      echo "ERROR: apt-upgrade succeeded with a broken package source!" >&2
      exit 1
    fi
    grep -q "^E: .*file:/nonexistent" <<<"$err"
    if grep -qx "$notice" <<<"$err"; then
      echo "ERROR: apt-upgrade waited for a broken package source!" >&2
      exit 1
    fi

    # Verify an update on a terminal upgrades without a question: nobody answers.
    rm /etc/apt/sources.list.d/broken.list
    publish 3
    echo "tester ALL=(root) NOPASSWD: /usr/bin/apt-get" >/etc/sudoers.d/attended
    timeout 60 script -qec "su - tester -c \"/usr/local/bin/tend --only packages\"" /dev/null </dev/null
    dpkg-query -W -f "\${Version}" tend-smoke | grep -qx 3
    echo "OK: '"$img"'"
  '
done
