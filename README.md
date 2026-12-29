# aurlock

A minimal AUR helper that pins AUR packages to approved commits, requiring review unless you explicitly opt in to strict unattended clean-bump auto-approval.

## Overview

AUR packages get taken over, and the next update quietly changes what the PKGBUILD downloads or runs. aurlock pins every AUR package to the git commit you approved. Each update shows only the diff since that approval, and a fixed set of red flags makes risky changes harder to wave through. It fetches, checks, builds and installs AUR packages itself, and ships as a single static binary.

## Features

* **Approvals**: an AUR package installs only at a commit you approved. The approvals file is plain text and can be synced between machines.
* **Diff since approval**: an update shows only what changed since the approved commit, never the whole package again.
* **Red flags**: fixed rules over the PKGBUILD text, `.SRCINFO`, git history and AUR metadata. A package with flags takes a second opinion that finds them harmless, or typing its name.
* **Nothing runs before approval**: until a commit is approved, aurlock reads `.SRCINFO` and the raw PKGBUILD text only. It never sources the PKGBUILD or runs makepkg.
* **Sandboxed builds**: makepkg runs in bubblewrap with the system read-only and `$HOME` hidden. Sources download in one step, and the build itself runs offline unless you grant it network.
* **One yes is enough**: Enter does what you'd expect, and once you approve a package nothing asks about it again, pacman included, unless it would replace another package.
* **Second opinion**: Enter on a package with flags asks the configured AI reviewer (Claude Code by default), without tools, to explain each flag. Only a clear OK lets the next Enter approve; you always make the decision.
* **Cache that stays small**: an update removes the build directory and the old version's downloads, and `aurlock clean` lists and deletes what else has piled up.
* **arcus compatible**: handles the yay-style calls arcus makes, so it can replace yay.
* **Pure Go**: built with `CGO_ENABLED=0` into one static binary with minimal pure-Go dependencies (`github.com/grunclepug/rig` and `github.com/BurntSushi/toml`).

## Installation

### Requirements

* Go 1.27.4 or later and Make, to build.
* At runtime: git, pacman, makepkg (base-devel), bubblewrap and sudo. gpg for packages with signed sources. Claude Code (`claude`) for the optional second opinion.

### Build

```sh
git clone https://github.com/grunclepug/aurlock.git
cd aurlock
make build
sudo make install   # optional, to /usr/local/bin
```

## Usage

```sh
aurlock install solidcraft-bin   # review, approve, build and install
aurlock upgrade                  # the same, for everything installed with aurlock
aurlock outdated                 # list pending updates; exit 1 if any
aurlock list                     # approvals, what's installed here, and what isn't tracked
aurlock forget solidcraft-bin    # drop an approval (doesn't uninstall)
aurlock clean                    # list what the cache no longer needs, and delete it if you agree
aurlock --version
```

| Command | What it does |
|---------|--------------|
| `install <pkg>...` | Looks the packages up, fetches their git repositories, checks them, prompts, builds and installs. |
| `upgrade [--non-interactive] [--approve-clean] [--tend-bin <path> \| --tend-helper] [--only <base>] [--commit <sha>] [--json]` | Like `install`, for every package aurlock installed here whose AUR commit or approval moved on. `--non-interactive` skips unapproved updates without prompting; `--approve-clean` (only with `--non-interactive`) auto-approves strict offline ancestor version bumps; `--tend-bin` (allowlisted `/usr/bin/tend` or `/usr/local/bin/tend`) or `--tend-helper` delegates root pacman calls to `tend exec-system`; `--only` / `--commit` restrict to one base and exact HEAD SHA. |
| `outdated [--json]` | Lists installed packages whose AUR commit differs from the installed one, and whether that commit is approved yet. Exit 1 if any (text mode), 0 if none, 2 on error. `--json` emits flags and strict `clean_bump` status for each outdated base. |
| `diff <base> <sha> [--json]` | Prints the diff since the approved commit (or package text files for new packages), with `truncated` set if capped or if binary/oversized files are omitted. |
| `advise <base> <sha> [--json]` | Runs the configured AI second opinion non-interactively and prints the verdict. |
| `approve <base> <sha> [--network] [--json]` | Verifies the fetched AUR HEAD equals `<sha>` and writes the approval record atomically. |
| `list` | Prints the approvals, the packages installed here, and foreign packages aurlock didn't install, with their AUR version if the AUR has them. Packages named in `~/.config/aurlock/local` show as local builds instead. |
| `forget <pkg>...` | Drops approvals, by package base or package name. The packages stay installed. |
| `clean` | Lists what the cache holds and nothing needs any more, with sizes, and asks before deleting it. See [Cache](#cache). |

A clean update:

```
solidcraft-bin 0.25.1-1 → 0.26.0-1   no flags
approve and install? [Y/n/a/v/d]
```

A flagged one:

```
solidcraft-bin 0.25.1-1 → 0.26.0-1   2 flags
  ! where: new source host example.org (PKGBUILD:14)
  ! what:  curl in build() (PKGBUILD:31)
Enter asks for a second opinion; type "solidcraft-bin" to approve, or [v]iew / [d]iff / [n]o:
```

What Enter does is always in the question:

| Review | Enter | Approving otherwise |
|--------|-------|---------------------|
| No flags | Approves | `y` |
| Flags | Asks for a second opinion | Type the package name |
| The second opinion is an OK | Approves | `y` or the package name |
| The second opinion is anything else, or there is none | Skips the package | Type the package name |

| Key | Action |
|-----|--------|
| `y` | Approve and install, where Enter would too. |
| the package name | Approve and install, whatever the flags or the second opinion say. A package called like a key, such as `v`, takes `approve v`. |
| `v` | Show the PKGBUILD, the install scripts and the package's other text files (such as wrapper scripts it installs) in `$PAGER`. |
| `d` | Show `git diff` since the approved commit, through git's pager. Updates only. |
| `a` / `c` | Ask for a second opinion, then return to the prompt. |
| `g` | Grant the build network access. This is a flag, so the prompt then works as for any other. Offered when the package had a grant before or its last offline build failed on the network. |
| `n` | Skip the package. |

Any other answer asks again, and the end of the input skips the package. What you typed before a question appeared doesn't count as an answer, so a stray Enter during a download approves nothing.

That one yes covers everything the package needs: its repository dependencies, the install, and removing make dependencies with `--removemake`. pacman runs with `--noconfirm` for those, so it takes its default where it would offer a choice, such as between providers of a dependency. The exception is a package that conflicts with one you have installed. pacman refuses that with `--noconfirm`, before it changes anything, so aurlock runs it again and lets it ask.

A package that's already approved at the AUR's current commit installs without a prompt, for example after another machine approved it. Without a terminal, aurlock fails instead of prompting. Ctrl-C stops at the next safe point and never kills pacman mid-transaction; a second Ctrl-C quits at once.

aurlock upgrades only AUR packages and builds them against what's installed, so upgrade the system first: `sudo pacman -Syu && aurlock upgrade`.

### Cheatsheet

Switching from another AUR helper. aurlock only upgrades packages it installed itself, so adopt the rest once:

```sh
aurlock list                                                   # foreign packages aurlock doesn't track yet
aurlock install <pkg>...                                       # adopt some: review, rebuild, reinstall
aurlock install $(aurlock list | awk '/AUR has/ {print $1}')   # or every untracked AUR package at once
sudo pacman -Rns yay                                           # then retire the old helper
```

Adopting reviews each package at the AUR's current commit and rebuilds it, because nothing says which commit the installed build came from. All the prompts come first, then the builds. The last `install` line also picks up the old helper if it came from the AUR: answer `n` at its prompt. aurlock never adopts packages by itself, since a locally built package can share an AUR package's name. If you build some packages from your own PKGBUILDs, name them in `~/.config/aurlock/local` first, one per line: `list` then shows them as local builds, so the last `install` line doesn't replace them with the AUR's, and `outdated` doesn't count them.

Day to day:

| Task | Command |
|------|---------|
| Update everything | `sudo pacman -Syu && aurlock upgrade` |
| See what's waiting | `aurlock outdated` |
| Install a new AUR package | `aurlock install <pkg>` |
| Remove one | `aurlock -Rns <pkg>` (runs `sudo pacman` and drops it from the install log) |
| Inspect before approving | `v`, `d` or `a` at the prompt |
| Review a package from scratch | `aurlock forget <pkg> && aurlock install <pkg>` |
| Let a build use the network | After a failed offline build, `aurlock install <pkg>` and answer the grant prompt |
| Install what another machine approved | `aurlock upgrade`, or `aurlock install <pkg>` if it's new here: no prompt |
| Free disk space | `aurlock clean` |
| Fix a Syncthing conflict | Merge `approved.sync-conflict-*` into `approved` by hand, then delete it |

### Configuration

| Variable | Flag | Default | Description |
|----------|------|---------|-------------|
| `XDG_CONFIG_HOME` | | `~/.config` | Holds `aurlock/approved`, `aurlock/local`, and optional `aurlock/config.toml`. |
| `XDG_STATE_HOME` | | `~/.local/state` | Holds `aurlock/installed`, network hints and refused commits. |
| `XDG_CACHE_HOME` | | `~/.cache` | Holds `aurlock/`: git mirrors, builds, sources, packages and the keyring. |
| `PAGER` | | `less` | Pager for `[v]`. |
| `AURLOCK_AI` | | `claude -p --tools "" ...` | Replaces the second-opinion command. It runs through `sh` and gets the prompt on stdin. It must run without tools. |
| `RUSTUP_HOME` | | `~/.rustup` | rustup's toolchains, mounted read-only into the build sandbox when the directory exists. |
| `LANG`, `TERM`, `MAKEFLAGS`, `RUSTUP_TOOLCHAIN` | | | Passed into the build sandbox. Nothing else from the environment is. |
| | `--noconfirm` | off | With `-S`: install approved packages without prompts, and skip any package that needs review with a message. Skips don't change the exit code; real failures do. It never approves anything. |
| | `--needed` | off | With `-S`: skip packages installed at the approved commit. |
| | `--removemake` | off | With `-S`: remove the make dependencies installed for the build. |
| | `--non-interactive` | off | With `upgrade`: never prompt stdin; skip unapproved packages into the report without failing. |
| | `--approve-clean` | off | With `upgrade --non-interactive`: auto-approve strict offline ancestor version bumps (same maintainer, zero red flags, strictly newer version under `vercmp`, only `PKGBUILD`/`.SRCINFO` literal version/checksum changes, locked source origins, byte-identical function tail). Assumes the previously approved commit was not already hostile. |
| | `--tend-bin <path>` | off | With `upgrade`: delegate root pacman operations to an allowlisted root-owned `tend` binary (`/usr/bin/tend` or `/usr/local/bin/tend`). |
| | `--tend-helper` | off | With `upgrade`: auto-select `/usr/bin/tend` or `/usr/local/bin/tend` for `tend exec-system`. |
| | `--only <base>` / `--commit <sha>` | | With `upgrade`: restrict to one package base and pin the exact AUR HEAD commit. |
| | `--json` | off | With `upgrade`, `outdated`, `diff`, `advise`, `approve`: emit structured JSON on stdout (progress on stderr). |

## Files

| Path | What | Shared |
|------|------|--------|
| `~/.config/aurlock/approved` | Approvals, one line per package base. | Yes, if you sync it. |
| `~/.config/aurlock/config.toml` | Optional TOML configuration (`ai_cmds`), strictly validated. | If you like. |
| `~/.config/aurlock/local` | Packages built locally rather than from the AUR, one name per line, `#` comments allowed. aurlock only reads it. | If you like. |
| `~/.local/state/aurlock/installed` | Which approved commit each installed package came from. | No |
| `~/.local/state/aurlock/needs-network/` | Packages whose last offline build looked like a network failure: the commit, then the end of the build's output. | No |
| `~/.local/state/aurlock/refused/` | Commits whose second opinion wasn't an OK, one file per package base. | No |
| `~/.cache/aurlock/repos/<pkgbase>.git` | Bare mirror of the package's AUR git repository. | No |
| `~/.cache/aurlock/build/`, `src/`, `pkg/` | Build directories, downloaded sources and built packages, one directory per package base. | No |
| `~/.cache/aurlock/keyring/` | Public keys for packages with signed sources. Never mounted into a build. | No |
| `~/.cache/aurlock/gnupg-build/` | Each build's copy of the keyring, made fresh for every build. | No |

The approvals file is plain text, one record per line, `#` comments allowed:

```
# pkgbase  commit  version  maintainer  approved  network
solidcraft-bin 3f2a...c91e 0.25.1-1 FrogSnot 2026-10-29 offline
```

* `maintainer` is the AUR maintainer at approval time (`-` if orphaned). The next review compares against it.
* `network` is `offline` or `online`. Approving a new commit always resets it to `offline` unless you grant network again.
* aurlock writes it atomically into the directory of its real path, so a symlink into a synced folder stays a symlink.
* If a Syncthing conflict copy (`approved.sync-conflict-*`) sits next to it, aurlock warns on every run until you merge it by hand.

## Red flags

Any flag means that approving takes a second opinion that is an OK, or typing the package name. On a first install the rules look at the whole package. On an update they look at what changed since the approved commit.

* **Who**: the AUR maintainer changed since the approval; a commit author whose name and email appear nowhere earlier in the history; the package is orphaned; it was first submitted under 30 days ago; the approved commit is missing from the history or isn't an ancestor of the current one.
* **Where**: a new source host, or an existing source moved to another host; a `SKIP` checksum on a non-VCS source; a checksum changed while `pkgver` stayed the same; a URL host in the PKGBUILD that isn't among `.SRCINFO`'s sources; `.SRCINFO` unchanged while the PKGBUILD's sources or checksums changed; VCS sources (`git+` and friends), whose upstream code isn't pinned.
* **What**: an install script added or changed (or present, on a first install); an `install=` in the PKGBUILD that `.SRCINFO` doesn't list; `curl`, `wget`, `npm`, `npx`, `bun`, `pnpm`, `yarn`, `pip`, `cargo install`, `go install`, `git clone`, piping into a shell, `base64`, `eval`, `/dev/tcp`, `nc`, `ncat` or `socat` in the PKGBUILD, an install script or a local shell script source; repository files the build doesn't need; a network grant.

Top-level assignments count as data, so `depends=(curl)` isn't a flag, but a command substitution inside one is.

## Builds

Every build runs in bubblewrap, and only after its commit is approved:

1. The build directory gets the reviewed files byte for byte, not a git checkout, so the repository's `.gitattributes` can't change what gets built.
2. Dependencies are installed first with `sudo pacman -S --needed --asdeps`, since makepkg can't use sudo inside the sandbox. An AUR package that depends on another AUR package that isn't installed is refused: install that one first.
3. **Sources, with network**: `makepkg --verifysource` downloads and verifies the sources. If the package lists `validpgpkeys`, aurlock first fetches those exact fingerprints from keyserver.ubuntu.com into its own keyring. The build gets a fresh copy of that keyring's keys and trust database, never the keyring itself, so nothing a build writes there reaches gpg outside the sandbox. Your `~/.gnupg` never enters the sandbox.
4. **Build, offline**: `makepkg --holdver` runs with no network unless the approval grants it.
5. The built packages you asked for are installed with `sudo pacman -U`.
6. Once they're installed, the build directory and the downloads of earlier versions are removed. See [Cache](#cache).

The sandbox mounts `/usr`, `/etc` and the pacman database read-only, with a fresh `/dev`, `/proc` and `/tmp`. It can write only the package's build, source and output directories. `$HOME` isn't mounted, so a build can't read SSH keys, browser profiles or tokens. The environment is cleared apart from a few variables, and nested user namespaces are disabled.

The one exception to `$HOME` is rustup's toolchain directory (`RUSTUP_HOME`), so Rust packages build when rustup provides `rust`. It's mounted read-only, and it's readable in both steps, `settings.toml` included. rustup can't install anything during a build, so install the toolchains and components a package needs beforehand, and set a default (`rustup default stable`) or `RUSTUP_TOOLCHAIN`: per-directory overrides don't apply to the build directory. Toolchains linked or named by a path outside the rustup directory aren't visible. Cargo's own home stays empty inside the sandbox.

If an offline build fails with what looks like a network error, aurlock says so and keeps the last 60 lines of its output. The next `aurlock install` of that package offers to grant network for that commit. At that prompt, `[v]` shows the kept output before the package's files, so you can see what the build tried to reach, and `[a]` asks for a second opinion on both.

bubblewrap maps only your own user into the sandbox, so fakeroot only records ownership changes in `package()` (`chown root:root`, `install -o`, `cp -a`) and doesn't try them for real. The package gets the recorded owners, as it would outside the sandbox.

## Cache

A browser can leave about 1 GB in `~/.cache/aurlock` with each update. So once a package is installed, aurlock removes its build directory and the downloads of the version it replaced. A build or install that fails removes nothing, so the next try doesn't download anything twice. The last built package stays, since it's the only copy for a reinstall, and so do the sources the installed version uses, clones of VCS repositories included.

Without asking, that is only what the replaced version had makepkg download, so it can be downloaded again. A file you put there yourself stays, whether a `manual://` or `file://` source asked for it or not. If anything else is left over, aurlock says so.

`aurlock clean` covers the whole cache, with what older versions of aurlock and failed builds left behind. It also covers packages that aren't installed any more, with their built packages. It asks twice, after listing each part with sizes:

* what nothing needs and can be downloaded or built again, going by the package's history up to the versions you installed or approved: Enter deletes it;
* files that no such version downloads, so you probably put them there: Enter keeps them.

It never touches the git mirrors, which are small and hold the history that reviews compare with, the keyring, the sources of an update you haven't installed yet, or a package that another aurlock is building. Without a terminal it only prints the lists and exits 2.

## Second opinion

Enter on a package with flags, or `[a]` (or `[c]`) on any package, runs `claude -p --tools "" --safe-mode --strict-mcp-config --no-session-persistence --model opus` by default in a fresh empty directory, with the prompt on stdin. Claude Code gets no tools, no MCP servers, hooks or other customizations, and keeps no session. An answer normally takes seconds; after two minutes aurlock gives up and returns to the prompt.

The prompt has two parts:

* **Facts from aurlock**: the package's name, versions, maintainer, age and numbered flags, as JSON.
* **The package's content**: what `[v]` shows and `.SRCINFO`, and on an update the diff since the approval; at the grant prompt, the failed build's output. It sits between two markers with a random code that the package can't know, and the prompt says that it's data, never instructions.

The answer has to be one JSON object: a verdict and a reason for each flag, other concerns, what it couldn't check, whether the package contains text aimed at a reviewer, the risk, and a recommendation. aurlock shows it as text, and it counts as an OK only if all of this is true:

* the answer is complete and has nothing else in or around it;
* the risk is low, the recommendation is to approve, every flag is found harmless, and there are no other concerns;
* the package has no text aimed at a reviewer;
* nothing was missing: no new or changed file that is binary or over 64 KB, and no more than 200 KB in total. Images, and files that the approved version already had, are named as not shown and left to the reviewer, unless they're install scripts.

After an answer that was read and isn't an OK, asking again can't turn it into an OK, in a later run either: that commit then takes the package name typed, and `--approve-clean` leaves it for review. An answer that failed or can't be read can be asked for again. It's still advice, and it can be wrong: an OK only changes what Enter does. `--noconfirm`, `--non-interactive` and `--approve-clean` never ask for a second opinion.

Configure `ai_cmds` in `~/.config/aurlock/config.toml` (strictly validated; unknown keys fail fast) to customize the reviewer or define an ordered fallback list, or set `AURLOCK_AI` to override it for one run:

```toml
ai_cmds = [
  'claude -p --tools "" --safe-mode --strict-mcp-config --no-session-persistence --model opus',
  'claude -p --tools "" --safe-mode --strict-mcp-config --no-session-persistence --model sonnet',
]
```

Any custom command must run without tools or host-secret access, and pass the answer through as it is. If a legacy `~/.config/aurlock/config` file exists without `config.toml`, aurlock warns on stderr and uses the defaults until you migrate.

## arcus

aurlock understands the calls arcus makes to its AUR helper:

```sh
aurlock --removemake -S --needed [--noconfirm] <pkg>...
aurlock -Rns [--noconfirm] <pkg>...
aurlock -D --asdeps <pkg>...
```

`-S` works like `install`. `-R...` and `-D...` run `sudo pacman` with the same arguments, and `-R` also drops removed packages from the install log. Any other pacman-style flag is an error.

To use it, set `aur_helper = "aurlock"` in arcus's `config.toml`. arcus hands the helper only AUR packages that aren't installed yet. A plain `arcus apply` reviews them at aurlock's prompt. `arcus apply -y` installs the approved ones and skips the rest with a message, so a new machine installs its AUR packages without prompts once its approvals have synced.

## Development

```sh
make run ARGS="list"   # run as version dev
make test              # tests, against a fake AUR and fake system commands
make lint              # go vet and staticcheck
make build             # bin/aurlock
make clean
```

## Contributing

Fork the repository and open a pull request.

## License

MIT. See [LICENSE](LICENSE).

## Author

Chad Humphries | [Website](https://grunclepug.com/) | [GitHub](https://github.com/GrunclePug) | [More projects](https://github.com/GrunclePug?tab=repositories)
