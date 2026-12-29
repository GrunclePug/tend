# tend

A configurable multi-distro system update workflow manager for Arch Linux, Debian, and Ubuntu.

## Overview

`tend` coordinates OS package upgrades, optional dotfiles git sync, optional [`arcus`](https://github.com/grunclepug/arcus) and AUR updates, custom user-space updaters, read-only post-upgrade health checks, and watched systemd service restarts through one deterministic pipeline. With no configuration file, it runs only OS package upgrades and OS post-checks; personal workflows live in `~/.config/tend/config.toml`. It runs interactively in a terminal or unattended over SSH with structured JSON reporting, and ships as a single static pure-Go binary.

## Features

* **Fixed safe backbone**: enforces safe update ordering (dotfiles pull before config, OS repo upgrades before AUR with Arch partial-upgrade guards, approval push even after partial failures, read-only post-checks last, and service restarts only interactively or via explicit subcommand).
* **Zero-config by default**: with no `config.toml`, runs only `pacman` or `apt-get` upgrades and OS health advisories (`.pacnew`/`.dpkg-dist`/`.ucf-dist`, `checkrebuild`, kernel reboot checks) with no personal defaults hardcoded.
* **Configurable user updaters**: define ordered `[[step]]` entries anchored after `packages` or `aur` using explicit argv arrays (never `sh -c`), automatic skipping when a tool is not installed, optional `required` and `interactive` flags, and bounded timeouts in unattended mode.
* **Watched service restarts**: configure `[[service]]` entries with custom drift-check commands and exact `/proc/self/cgroup` self-restart refusal, prompted interactively at the end of a run or invoked explicitly via `tend restart <name>`.
* **Optional dotfiles, `arcus`, and AUR integration**: fast-forward dotfiles sync with deterministic 6-column `aurlock` approval merging (derived automatically from `~/.config/aurlock/approved`), `arcus apply` / `--plan-hash` support, and `aurlock` (unattended or interactive) plus `yay`/`paru` (interactive only).
* **Scoped root boundary**: `tend exec-system` runs ahead of config loading, scrubs its environment, parses strict positional arguments, and only executes fixed operations — never user commands from `config.toml`.
* **An SSH key that can only update**: with `tend gate` as its forced command, a key can start the checks and updates of a tool such as [`backplane`](https://github.com/grunclepug/backplane) and nothing else.
* **Restarts for machines that allow it**: `tend reboot` restarts a machine only if its own root-owned file says so, a restart is due and nothing important is running.
* **Disconnect-safe unattended runs**: absorbs `SIGHUP`/`SIGPIPE` in `--non-interactive`/`--json` mode, isolates transactions from SSH drops, and persists atomic run state under `~/.local/state/tend/runs/`.
* **Waits for a busy `apt`**: unattended runs on Debian and Ubuntu wait while another process, such as `apt-daily.timer`, refreshes the package lists or downloads packages, up to two minutes for each.
* **Single static binary**: pure Go (`CGO_ENABLED=0`) with TOML configuration and shared OS helpers from `github.com/grunclepug/rig`.

## Installation

### Requirements

* Arch Linux, Debian 13, Ubuntu 24.04, or Ubuntu 26.04 with `sudo`
* Optional GNU `diff` (diffutils) for interactive configuration comparisons
* To build from source: Go 1.27.4 or newer and Make

### Download

Each GitHub release publishes static `linux/amd64` and `linux/arm64` binaries plus `SHA256SUMS`:

```sh
ARCH=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')
VER=$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/grunclepug/tend/releases/latest | sed 's|.*/||')
TMP=$(mktemp -d)
curl -fsSL "https://github.com/grunclepug/tend/releases/download/${VER}/SHA256SUMS" -o "$TMP/SHA256SUMS" &&
  curl -fsSL "https://github.com/grunclepug/tend/releases/download/${VER}/tend-linux-${ARCH}" -o "$TMP/tend-linux-${ARCH}" &&
  (cd "$TMP" && sha256sum -c --ignore-missing SHA256SUMS) &&
  sudo install -m 0755 -o root -g root "$TMP/tend-linux-${ARCH}" /usr/local/bin/tend &&
  rm -rf "$TMP"
```

### Build

```sh
git clone https://github.com/grunclepug/tend.git
cd tend
make build
sudo make install    # installs to /usr/local/bin/tend (or PREFIX=/usr for package builds)
```

Standalone installs at `/usr/local/bin/tend` can update in place with `tend update`. Package-managed installs at `/usr/bin/tend` refuse `tend update` so the package manager stays authoritative.

## Usage

```sh
tend run --help                             # show flags for a subcommand
tend                                        # interactive run of the configured workflow
tend --skip packages                        # skip OS package upgrades
tend --only rustup,flatpak                  # run specific stages or configured steps
tend check --json                           # read-only pending updates, advisories, and last run
tend check --rescan                         # bypass rebuild cache and force a fresh checkrebuild scan
tend --only post-checks                     # check advisories and offer configuration diffs without upgrading
tend restart <service>                      # restart a configured [[service]] outside its cgroup
tend diff-aur <pkgbase> <commit> --json     # inspect AUR diff (requires aur = "aurlock")
tend advise-aur <pkgbase> <commit> --json   # AI second opinion via aurlock
tend approve-aur <pkgbase> <commit> --install --json
tend dot-fetch --json                       # fetch the dotfiles upstream and compare it with the checkout
tend containers --json                      # list the Docker containers without starting Docker
tend reboot -n                              # say whether the machine would restart now
tend reboot                                 # restart it if it's allowed, due and not busy
tend update                                 # checksum-verified self-update (/usr/local/bin/tend only)
tend version                                # print version and exit
```

Starting `tend` on a terminal is the yes to an ordinary update, so `pacman`, `apt-get`, `arcus update` and `arcus apply` run without another question. They still ask, or stop, if something else would happen:

* `pacman` asks if the upgrade would replace a package, put a version that isn't newer in place of an installed one, conflict with an installed package, need a held one (`IgnorePkg`, `IgnoreGroup`) or bring a new one that may be one of several to choose from, or if `tend` can't tell. It imports a missing signing key by itself, and by default accepts it only if a key it already trusts has signed it.
* `apt-get` never removes a package here, and stops rather than change a held one. `dpkg` still asks about configuration files you edited.
* `arcus apply` asks about a plan that removes or replaces something, and about [a few other things](https://github.com/grunclepug/arcus/blob/master/docs/configuration.md#confirmation). An `arcus` older than 0.26.0 always asks.
* The AUR helper asks as usual, and so does `tend` before it restarts a service.

### Configuration

`tend` reads `~/.config/tend/config.toml` (or `$XDG_CONFIG_HOME/tend/config.toml` when set to an absolute path) once at startup before any dotfiles pull. Run state defaults to `~/.local/state/tend` and follows an absolute `XDG_STATE_HOME`. Unknown keys are rejected. Every key is optional:

```toml
packages = true              # Arch pacman / Debian & Ubuntu apt-get (default: true)
checks   = true              # OS config drift, checkrebuild, reboot checks (default: true)
dotfiles = "~/dotfiles"      # optional git checkout: pull before updates, push tracked aurlock approvals
arcus    = false             # optional arcus apply + arcus doctor integration (default: false)
aur      = "aurlock"         # optional Arch AUR helper: "aurlock" | "yay" | "paru" (default: "")

[[step]]
name = "rustup"              # ^[a-z0-9][a-z0-9-]{0,31}$; usable in --only / --skip
run  = ["rustup", "update", "stable"]
# after       = "packages"   # "packages" (default) | "aur"
# required    = false        # true aborts remaining upgrade stages on failure
# interactive = false        # true skips in --non-interactive runs
# timeout     = "30m"        # unattended timeout (1s..4h, default 30m)

[[step]]
name  = "flatpak"
run   = ["flatpak", "update", "--user", "-y"]
after = "aur"

[[service]]
name    = "myapp"
unit    = "myapp.service"          # systemd --user unit; exact cgroup self-restart guard
check   = ["myapp-check-stale"]    # exit 0 current, exit 1 pending (optional stdout "have -> want")
restart = ["systemctl", "--user", "restart", "myapp.service"]
```

Steps and service commands run as the invoking user — `tend` refuses to execute config-driven subcommands as root (`EUID 0`), and `config.toml` rejects direct privilege escalators (`sudo`, `doas`, `pkexec`, `su`, `run0`) in `argv[0]` as a sanity lint. Missing executables in optional `[[step]]` entries skip cleanly so one `config.toml` can be shared across machines (a missing executable in a `required = true` step fails the run). Leading `~/` is expanded in `dotfiles` and command executable paths (`argv[0]`).

## Restarting the Machine

`tend reboot` is for a tool that restarts servers at night after an update. It does nothing on a machine without its own `/etc/tend/reboot.toml`, whoever asks:

```toml
enabled = true

[[busy]]                       # optional, any number
name    = "backup"
run     = ["/usr/local/bin/backup-idle"]
# timeout = "10s"              # 1s..1m, default 10s
```

```sh
sudo install -D -m 0644 reboot.toml /etc/tend/reboot.toml
tend reboot -n
```

The file has to belong to root, and nobody else may be able to write to it. Don't share it between machines, and don't let a dotfiles tool install it.

A check that ends with exit status 0 says that the machine may restart. Any other status, a timeout and a check that can't be started all count as busy, and the first line it prints is the reason. Checks run as the user who starts `tend`, never as root, and all at the same time. A machine is always busy during a `tend` run, while `arcus` or `pacman` is working, while another account has `tend` or `arcus` open, and while a program blocks the shutdown, as `apt` does (`systemd-inhibit --list` shows them). Once a restart is on its way, `tend` starts no new run.

`tend reboot --json` prints one object with a `status`:

| `status` | Meaning | Exit status |
|----------|---------|-------------|
| `restarting` | The machine goes down in about five seconds. `reason` says why it was due. | 0 |
| `not_due` | There is no reason to restart. | 0 |
| `busy` | `busy` lists what is running, each with a `name` and a `reason`. | 0 |
| `off` | This machine doesn't allow it. | 0 |
| `blocked` | Something is wrong, for example a mistake in the file or a missing `sudo` rule. `error` says what. | 1 |

With `-n`, the status is `free` instead of `restarting` and nothing happens. `tend check --json` has `features.reboot` for machines that allow restarts, also when the file has a mistake, and `advisories.reboot_required` says whether one is due.

On Arch, a restart is due when the running kernel is gone from `/usr/lib/modules`. On Debian and Ubuntu, it is due when `/var/run/reboot-required` exists. Debian only creates that file with a package such as `unattended-upgrades`, so a newer kernel in `/boot` counts too, if it has the same flavour as the running one (`amd64`, `cloud-amd64`, `generic`), was installed since the machine started, and `dpkg` has finished with every package. A machine whose boot loader is set to an older kernel therefore isn't restarted again and again. A kernel that was replaced without a new version isn't noticed. In containers and on Proxmox VE, only the file counts.

## Listing Containers

`tend containers --json` lists all Docker containers with `name`, `image`, `state`, `status`, `ports` and the Compose `project`, as `docker ps` prints them. It never starts Docker. Its `status` is `ok`, `not_installed`, `not_running`, `not_allowed` without its `sudo` rule, `no_answer` when Docker takes longer than 15 seconds, or `blocked` with an `error`.

## Saved run reports

Each run saves its report as `runs/<run_id>.json` in the state directory, updates it between stages and writes it a last time at the end. The newest 20 are kept, and `tend check --json` returns the last one as `run_state`. A run refused before it starts, because of a configuration error or because another run holds the lock, saves nothing. `--run-id` gives a run an ID of your own. If there is already a report with it, the run is refused, so it never replaces another run's report.

A report that cannot be saved never stops an update or changes its status or exit code. If the final report was not saved, `--json` output has a `run_state_error` field with the reason, and other runs show a warning in the summary. The field is absent when the report was saved. The first failed save before that is logged to stderr.

## Post-update review

A run can finish with `completed` and still show `needs_review` under `post-checks`. These checks report what they found on disk, including files left by earlier updates.

On Arch, run `checkrebuild -v` to investigate flagged packages. The scanner can miss libraries supplied by an application's launcher or flag an optional component. Confirm a library is required and missing before using a rebuild hint. Tend never rebuilds a package based on this check.

Both `tend` and `tend check` list pending or saved configuration files (`.pacnew`, `.pacsave`, `.pacsave.N`, `.dpkg-dist`, `.dpkg-new` and `.ucf-dist`). After a completed interactive run, enter a file number to compare the installed file with the listed copy. The `-` lines come from the installed file and the `+` lines from the copy. Choose another number to keep reviewing or press Enter to finish. Use `tend --only post-checks` to return later.

The list holds at most 64 files. Past that, merge or remove some and check again to see the rest. When the scan stops early, at the limit or on a timeout, the list says more files may need review, and `--json` output sets `"pacnew_partial": true` under `advisories`. Directories your user cannot read are skipped and don't count as an incomplete list.

Comparisons are read-only and may show sensitive values. Tend only offers them when both input and output are terminals, after saving the report and releasing the update lock. It skips inaccessible files, symlinks and missing counterparts. It never saves diff contents. `tend check`, `--json` and `--non-interactive` never prompt for comparisons.

## Opt-in `sudoers` Rules

`tend` never deploys `sudoers` rules automatically. On hosts opted into unattended remote updates, install `/etc/sudoers.d/tend` (`chmod 0440`) matching the single installed binary path (`/usr/bin/tend` for package-managed Arch builds, or `/usr/local/bin/tend` for standalone installs) and validate with `sudo visudo -cf /etc/sudoers.d/tend`:

```sudoers
# Arch Linux — official repo upgrades only (replace /usr/bin/tend with /usr/local/bin/tend if standalone):
<user> ALL=(root) NOPASSWD: /usr/bin/tend exec-system -proto 1 -op probe
<user> ALL=(root) NOPASSWD: /usr/bin/tend exec-system -proto 1 -op pacman-upgrade

# Arch Linux — optional remote AUR installs (root-equivalent for <user>; opted-in hosts only):
<user> ALL=(root) NOPASSWD: /usr/bin/tend exec-system -proto 1 -op pacman-deps -- *
<user> ALL=(root) NOPASSWD: /usr/bin/tend exec-system -proto 1 -op pacman-install-aur -- *
<user> ALL=(root) NOPASSWD: /usr/bin/tend exec-system -proto 1 -op pacman-remove -- *

# Every distribution, with the path of its `tend` — optional `tend containers` and `tend reboot`:
<user> ALL=(root) NOPASSWD: /usr/bin/tend exec-system -proto 1 -op containers
<user> ALL=(root) NOPASSWD: /usr/bin/tend exec-system -proto 1 -op reboot

# Debian 13 / Ubuntu 24.04 / Ubuntu 26.04:
<user> ALL=(root) NOPASSWD: /usr/local/bin/tend exec-system -proto 1 -op probe
<user> ALL=(root) NOPASSWD: /usr/local/bin/tend exec-system -proto 1 -op apt-upgrade
```

The rules for `containers` and `reboot` are safe to have everywhere: one reads a fixed list, and the other refuses on a machine whose `/etc/tend/reboot.toml` doesn't allow a restart, or while none is due. `tend update` self-update is never authorized in `NOPASSWD`. Remove any stale second copy if migrating between `/usr/local/bin/tend` and `/usr/bin/tend`.

## Limiting an SSH Key

A key that a server uses to keep this machine updated doesn't need a shell. Make `tend gate` its forced command in `~/.ssh/authorized_keys`:

```
restrict,command="/usr/bin/tend gate" ssh-ed25519 AAAA... backplane
```

`sshd` then starts the gate, whatever the client asks for. The gate lets through what `backplane` sends, checks every flag and operand, and starts the program itself, without a shell:

| Program | Commands |
|---------|----------|
| `tend` | `check`, `dot-fetch`, `containers`, `diff-aur`, `run`, `approve-aur`, `advise-aur`, `restart`, `reboot` |
| `arcus` in `/usr/bin` or `/usr/local/bin` | `status`, and `apply`, `on`, `off` and `rollback` as a preview or with the hash of a plan |

All of them only in their unattended form with JSON output or a plan hash. Everything else ends with exit status 126: a shell, `scp` and `sftp`, `sudo`, `tend update` and any other flag. `restrict` turns off port forwarding and terminals. Refused commands and those that change something are in the system log under `tend-gate`.

* `tend gate --read-only` leaves only the commands that change nothing.
* The key can still do what an update does: upgrade packages, pull the dotfiles that are on their upstream, approve AUR commits, switch `arcus` modules, and restart a machine that allows it when that's due. The gate can't tell whether a person asked for it.
* Keep another key or a console login, because this one can't repair anything. After going back to a `tend` without the gate, it can't even sign in until you update `tend` or change the line.

## Development

```sh
make run              # run locally as version dev
make test             # run all tests with -race
make fmt              # format Go files
make lint             # run go vet and staticcheck
make build            # build static bin/tend
make release-binaries # build linux/amd64 and linux/arm64 + SHA256SUMS in dist/
make ci               # run fmt-check, lint, test, and build
make clean            # remove bin/ and dist/
```

## Contributing

Fork the repository and open a pull request.

## License

MIT. See [LICENSE](LICENSE).

## Author

Chad Humphries | [Website](https://grunclepug.com/) | [GitHub](https://github.com/GrunclePug) | [More projects](https://github.com/GrunclePug?tab=repositories)
