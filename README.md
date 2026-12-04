# tend

Unified, zero-dependency Go system updater for Arch Linux, Debian 13 (Trixie), Ubuntu 24.04 (Noble), and Ubuntu 26.04 (Resolute).

`tend` coordinates `dot` git synchronization, OS repo upgrades (`pacman` / `apt-get`), Rust toolchains (`rustup`), CLI tools (`claude`, `codex`, `agy`), `arcus`, `aurlock` (Arch), read-only post-upgrade advisories, and `t3code.service` restarts — interactively on a terminal or unattended over SSH via Backplane.

## Install

Static `CGO_ENABLED=0` binaries (`linux/amd64` and `linux/arm64`) are published on GitHub Releases and installed root-owned at `/usr/local/bin/tend`:

```sh
ARCH=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')
VER=$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/grunclepug/tend/releases/latest | sed 's|.*/||')
TMP=$(mktemp -d)
curl -fsSL "https://github.com/grunclepug/tend/releases/download/${VER}/SHA256SUMS" -o "$TMP/SHA256SUMS" &&
  curl -fsSL "https://github.com/grunclepug/tend/releases/download/${VER}/tend-linux-${ARCH}" -o "$TMP/tend-linux-${ARCH}" &&
  (cd "$TMP" && sha256sum -c --ignore-missing SHA256SUMS) &&
  sudo install -m 0755 -o root -g root "$TMP/tend-linux-${ARCH}" /usr/local/bin/tend
rm -rf "$TMP"
```

## Usage

```sh
tend                                        # interactive full update
tend --skip packages                        # skip OS repo upgrade
tend check --json                           # read-only status check
tend diff-aur <pkgbase> <commit> --json     # inspect AUR diff
tend advise-aur <pkgbase> <commit> --json   # AI second opinion via aurlock
tend approve-aur <pkgbase> <commit> --install --json
tend restart-t3                             # restart t3code.service outside its cgroup
tend update                                 # checksum-verified self-update (manual sudo)
```

## Opt-in `sudoers` Rules (Per-Host Only)

`tend` never deploys `sudoers` rules automatically. On hosts where unattended remote updates are opted in, install the appropriate snippet under `/etc/sudoers.d/tend` (`chmod 0440`) and validate with `sudo visudo -cf /etc/sudoers.d/tend`:

```sudoers
# Arch Linux — official repo upgrades only:
<user> ALL=(root) NOPASSWD: /usr/local/bin/tend exec-system -proto 1 -op probe
<user> ALL=(root) NOPASSWD: /usr/local/bin/tend exec-system -proto 1 -op pacman-upgrade

# Arch Linux — optional remote AUR installs (NOTE: root-equivalent for <user>;
# add ONLY on opted-in hosts, same trust tier as arcus exec-system):
<user> ALL=(root) NOPASSWD: /usr/local/bin/tend exec-system -proto 1 -op pacman-deps -- *
<user> ALL=(root) NOPASSWD: /usr/local/bin/tend exec-system -proto 1 -op pacman-install-aur -- *
<user> ALL=(root) NOPASSWD: /usr/local/bin/tend exec-system -proto 1 -op pacman-remove -- *

# Debian 13 / Ubuntu 24.04 / Ubuntu 26.04:
<user> ALL=(root) NOPASSWD: /usr/local/bin/tend exec-system -proto 1 -op probe
<user> ALL=(root) NOPASSWD: /usr/local/bin/tend exec-system -proto 1 -op apt-upgrade
```

`tend update` self-update is intentionally never listed in `NOPASSWD`.
