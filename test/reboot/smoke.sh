#!/usr/bin/env bash
# Restarts containers that run systemd with `tend reboot`, sent through `tend gate` over SSH.
# Needs Podman, which can run systemd in a container.
set -euo pipefail

BIN="$(realpath "${1:?usage: $0 <path-to-static-tend-binary>}")"
NAME="tend-reboot-smoke-$$"
trap 'podman rm -f -t 0 "$NAME-debian" "$NAME-ubuntu" "$NAME-arch" >/dev/null 2>&1 || true; podman rmi -f "$NAME-debian" "$NAME-ubuntu" "$NAME-arch" >/dev/null 2>&1 || true' EXIT

# smoke <name> <image> <command that installs what the test needs> <command that makes a restart due>
smoke() {
  local box="$NAME-$1" image="$2" install="$3" due="$4" out before
  podman build -q -t "$box" - >/dev/null <<EOF
FROM $image
RUN $install && useradd -m -s /bin/bash tester && ssh-keygen -A
CMD ["/sbin/init"]
EOF
  podman run -d --name "$box" --systemd=always --cap-add=SYS_ADMIN,AUDIT_WRITE -v "$BIN:/usr/local/bin/tend:ro" "$box" >/dev/null
  podman exec -i "$box" bash -euo pipefail <<'EOF'
    for _ in $(seq 50); do [ -S /run/dbus/system_bus_socket ] && break; sleep 0.2; done
    systemctl start systemd-logind
    mkdir -p /run/sshd ~tester/.ssh
    ssh-keygen -q -t ed25519 -N "" -f /root/key
    echo "restrict,command=\"/usr/local/bin/tend gate\" $(cat /root/key.pub)" >~tester/.ssh/authorized_keys
    chown -R tester: ~tester/.ssh
    chmod 700 ~tester/.ssh
    echo "tester ALL=(root) NOPASSWD: /usr/local/bin/tend exec-system -proto 1 -op reboot" >/etc/sudoers.d/tend
    rm -f /run/nologin
    [ -e /run/sshd.pid ] || "$(command -v sshd)"
EOF
  reboot() {
    podman exec "$box" ssh -i /root/key -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o LogLevel=ERROR \
      tester@localhost /usr/local/bin/tend reboot --json || true
  }
  direct() { podman exec -u tester "$box" sudo -n /usr/local/bin/tend exec-system -proto 1 -op reboot 2>&1 || true; }
  allow() { podman exec -i "$box" install -D -m 0644 /dev/stdin /etc/tend/reboot.toml; }
  expect() { grep -qF -- "$2" <<<"$3" || { echo "ERROR: $1: $2 is missing in: $3" >&2; exit 1; }; }

  podman exec "$box" sh -c "$due"
  expect "$1, no file" '"status": "off"' "$(reboot)"
  expect "$1, no file, straight to root" "doesn't allow restarts" "$(direct)"

  allow <<<"enabled = true"
  podman exec "$box" chown tester /etc/tend/reboot.toml
  expect "$1, not root's file" 'only root can change' "$(reboot)"
  expect "$1, not root's file, straight to root" 'only root can change' "$(direct)"

  allow <<<$'enabled = true\n[[busy]]\nname = "players"\nrun = ["sh", "-c", "echo two are online; exit 1"]'
  expect "$1, busy" '"reason": "two are online"' "$(reboot)"

  allow <<<"enabled = true"
  podman exec -d "$box" systemd-inhibit --what=shutdown --who=updater --why=writing sleep 3
  sleep 1
  expect "$1, inhibited" '"name": "updater"' "$(reboot)"
  podman exec -d "$box" bash -c 'exec -a tend sleep 3' # an update of another account
  sleep 1
  expect "$1, somebody else's update" '"reason": "another account runs it"' "$(reboot)"
  sleep 3

  before=$SECONDS
  out=$(reboot)
  expect "$1, free" '"status": "restarting"' "$out"
  expect "$1, an update at the last moment" 'about to go down' "$(podman exec -u tester "$box" /usr/local/bin/tend --non-interactive --json 2>&1 || true)"
  timeout 60 podman wait "$box" >/dev/null || { echo "ERROR: $1 never went down" >&2; exit 1; }
  ((SECONDS - before >= 4)) || { echo "ERROR: $1 went down too early" >&2; exit 1; }
  echo "OK: $1 went down $((SECONDS - before)) seconds after it was asked"
}

APT="apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends systemd systemd-sysv dbus sudo openssh-server >/dev/null"
smoke debian docker.io/library/debian:13 "$APT" "touch /var/run/reboot-required" &
smoke ubuntu docker.io/library/ubuntu:24.04 "$APT" "touch /var/run/reboot-required" &
# The kernel of the host is never installed in the container, so a restart is always due.
smoke arch docker.io/library/archlinux:base "pacman -Syu --noconfirm --needed systemd dbus sudo openssh >/dev/null" true &
failed=0
for job in $(jobs -p); do wait "$job" || failed=1; done
exit $failed
