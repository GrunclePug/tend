#!/usr/bin/env bash
# Signs in to a real sshd with a key that is held to `tend gate`, and tries to get past it.
# ENGINE=podman uses Podman instead of Docker.
set -euo pipefail

BIN="$(realpath "${1:?usage: $0 <path-to-static-tend-binary>}")"
ENGINE="${ENGINE:-docker}"

"$ENGINE" run --rm -v "${BIN}:/tmp/tend-bin:ro" docker.io/library/debian:13 bash -euo pipefail -c '
  export DEBIAN_FRONTEND=noninteractive
  apt-get update -qq
  apt-get install -y -qq --no-install-recommends openssh-server sudo >/dev/null
  tend=/usr/local/bin/tend
  install -m 0755 /tmp/tend-bin $tend
  useradd -m -s /bin/bash tester
  echo "tester ALL=(root) NOPASSWD: $tend exec-system -proto 1 -op probe" >/etc/sudoers.d/tend
  ssh-keygen -q -t ed25519 -N "" -f /tmp/key
  mkdir -p /run/sshd
  /usr/sbin/sshd
  opts="-i /tmp/key -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o LogLevel=ERROR"
  key() { install -D -o tester -m 0600 /dev/null ~tester/.ssh/authorized_keys; echo "$1 $(cat /tmp/key.pub)" >~tester/.ssh/authorized_keys; }
  run() { timeout 60 ssh $opts "$@" </dev/null; }
  refused() {
    local status=0
    run "$@" >/dev/null 2>&1 || status=$?
    [ $status = 126 ] || { echo "ERROR: exit $status instead of 126 for: $*" >&2; exit 1; }
  }
  host=tester@localhost

  key "restrict,command=\"$tend gate\""
  run $host true
  run $host "$tend check --json --probe-sudo" | grep -q "\"sudo_ready\": true"
  run $host "$tend containers --json" | grep -q "\"status\": \"not_installed\""
  run $host "$tend reboot --json" | grep -q "\"status\": \"off\""
  refused $host
  refused $host id
  refused $host "/bin/sh -s"
  refused $host "$tend check --json; touch /tmp/owned"
  refused $host "$tend check --json
touch /tmp/owned"
  refused $host "$tend check --json --run-id \$(touch /tmp/owned)"
  refused $host "echo x >>.ssh/authorized_keys"
  refused $host "sudo -n $tend exec-system -proto 1 -op probe"
  refused $host "$tend update"
  refused -s $host sftp
  if run -tt $host true 2>/dev/null; then echo "ERROR: got a terminal" >&2; exit 1; fi
  [ ! -e /tmp/owned ]
  # Backplane tries the other path of a program after 127.
  missing() {
    local status=0
    run $host "$1" 2>/dev/null || status=$?
    [ $status = 127 ] || { echo "ERROR: exit $status instead of 127 for: $1" >&2; exit 1; }
  }
  missing "/usr/bin/tend check --json"
  missing "/usr/bin/arcus status -json"
  missing "/usr/local/bin/arcus status -json"
  printf "#!/bin/sh\necho started \"\$@\"\n" >/usr/bin/arcus
  chmod 755 /usr/bin/arcus
  [ "$(run $host "/usr/bin/arcus status -json")" = "started status -json" ]
  missing "/usr/local/bin/arcus status -json"

  key "restrict,command=\"$tend gate --read-only\""
  run $host "$tend check --json" | grep -q "\"schema_version\": 2"
  refused $host "$tend run --non-interactive --json --run-id r"
  refused $host "$tend reboot --json"
  echo OK
'
