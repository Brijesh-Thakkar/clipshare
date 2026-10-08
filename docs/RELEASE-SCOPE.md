# ClipShare v2.0.0: what it is, what it is not, and what must be true before the tag

Written 2026-10-08 as a scoping document: nothing here is built by writing it. It is meant to be a **fixed, finishable list**. A new item
may be added only by moving an existing one out, or by the owner saying so in `DECISIONS.md`.

## 1. What v2.0.0 is

A peer-to-peer clipboard synchroniser for machines on **one local network**, running **Linux under X11 (including XWayland)**, that
shares **text and PNG images**, protected by a **shared password**, installed as a **systemd user service**.

**In v2.0.0**

| Area | Included |
|---|---|
| Platform | Linux, X11 and XWayland, via `xclip` for data and XFixes events for change detection (polling as fallback). Tested on Ubuntu with GNOME (Wayland session, XWayland clients) |
| Content | Plain text (UTF-8) and PNG images, validated on send and receipt; items up to `max-payload-size` (default about 10 MB) |
| Security | Shared password, Argon2id key derivation, AES-256-GCM with the header authenticated, replay protection, authenticated discovery, hostile-peer limits. Threat model: `docs/THREAT_MODEL.md` (every holder of the password is fully trusted) |
| Protocol | Wire protocol **version 3** as specified in `docs/WIRE.md` (clip, ref/fetch/data for large items, ack). v2.0.0 **freezes** version 3: any incompatible change needs a new protocol version and a major release |
| Behaviour | Newest-copy-wins conflict resolution, debounced pull for large items, acknowledgements, bounded retry of rejected copies, every discarded copy reported in the log |
| Operations | systemd **user** unit (`Type=notify`, hardening directives), install script, YAML config + flags, `-password-file`, log lines as the only feedback channel |
| Quality gates | Unit, e2e, fuzz, netns and systemd tests; falsifiability evidence for tests; `docs/` describing design, decisions, measurements |

## 2. What v2.0.0 is not (post-2.0, explicitly out)

- Wayland **native** backend (`wl-clipboard`/protocol); XWayland only.
- Android client.
- **Noise_XX** pairing (per-device identity, revocation, forward secrecy).
- **NFC** tap-to-pair.
- Tray app / any GUI.
- **IPC control channel** (`pkg/ipc` stays empty).
- **macOS and Windows** backends.

Also out, listed so nobody assumes them: compression (decision pending after the M4 measurement; if built it is a v2.x feature using the reserved flag
bit, not part of this tag), HTML/rich text and file lists, IPv6 discovery, clipboard history, sync beyond one broadcast domain, packaging
beyond a tarball (deb/rpm/AUR/snap), honouring password-manager "do not record" hints, a Windows/macOS cross-build that works.

## 3. The checklist (every item must be DONE before the tag)

Status as of 2026-10-08. "Owner" marks something only the repository owner can do.

| # | Item | Status |
|---|---|---|
| 1 | **GATE A passed on two real machines**: `scripts/lan-test.sh` matrix (text, 1 MiB text, ~2 MB PNG via announce/fetch + INCR, inline PNGs, burst) with PASS on both machines and the `report` criteria met; includes the ack path (no WARN lines) | **OUTSTANDING** (no second machine; the script is ready and its one-host self-check passes) |
| 2 | **Private vulnerability reporting enabled**, the `SECURITY.md` TODO resolved (fallback paragraph and "not confirmed" sentence deleted) | **DONE**: the owner enabled it (2026-10-08, stated by the owner; not independently verifiable from here) and `SECURITY.md` now points at GitHub's "Report a vulnerability" flow with the direct advisory link. Worth one test report from a second account before the tag |
| 3 | **README accurate against actual behaviour**: the flag/key/default table is test-enforced; the prose is not. A final line-by-line pass, in particular: the sandbox-directive claims (`ProtectSystem`, `ProtectHome`, `ProtectHostname` ... are silently ignored on Ubuntu with AppArmor user-namespace restrictions), supported desktops (only GNOME/Ubuntu tested), "What ClipShare tells you", security limits | **DONE (2026-10-08, line by line against the code)**. Corrected: "only plain text" (text and PNG), "changes are detected by polling" (events are the default), the supported-platform statement (added: Ubuntu/GNOME/XWayland only, no native Wayland), `ProtectHostname` and the other ignored directives, the netns instructions (xprobe, `NETNS_REQUIRE_X11`, `PATH` through sudo), the CI/bubblewrap statement (CI skips the no-network test), the project layout, the systemd version claim (documented minimum, tested on 259 only), and a log-table row for the beacon warning and for startup content. Re-check if any behaviour changes before the tag |
| 4 | **CONTRIBUTING.md and CODE_OF_CONDUCT.md present** (the engineering rules in `STATUS.md` section 5 are the source for CONTRIBUTING) | **DONE and verified**: (a) the owner diffed the Code of Conduct against the official Contributor Covenant 2.1 text on 2026-10-08: the only differences are the filled-in contact line and two blank lines. Remaining owner choice: (b) its enforcement contact is "GitHub: the private reporting form, or the maintainer's profile" because I would not publish your email address without being asked: replace it with an address if you want one |
| 5 | **CI green, including `-race` and cross-compile**, on GitHub, on the tag commit. Needs: `CLIPSHARE_REQUIRE_*` jobs passing there (GTK, Xvfb, xclip installed); cross-compile job changed to the targets in scope (linux/amd64 and linux/arm64) instead of macOS; the netns job promoted from `continue-on-error` after one green run | **DONE for `main` at `ef147bc` (CI run 37793842980 green: build & test, cross-compile, and the blocking netns job including scenarios 3-4); a green run on the tag commit is the only thing left.** Config: cross-compile is linux/amd64 + linux/arm64 (macOS dropped), the netns job is blocking and now installs xclip and xvfb and sets `NETNS_REQUIRE_X11=1`, and a test (`cmd/clipshare/ci_test.go`) checks the workflow (gofmt, vet, build, `go test -race ./...`, required prerequisites, no `continue-on-error`, arm64 present, no darwin) and that the gofmt gate really fails on an unformatted file. The no-network (bubblewrap) test is skipped on the runners. Two things CI taught us: it DID fail on a broken commit (the PRs for M3.5/M3.6 failed on a flaky test of mine, fixed in `fa1438d`), and the netns job's earlier green had skipped scenarios 3-4 for lack of xclip/Xvfb, so scenarios 3-4 run in CI for the first time with this change |
| 6 | **LICENSE present and linked correctly** (MIT, copyright 2026 Brijesh Thakkar; README badge and link) | **DONE** (re-check the year and holder on the tag commit) |
| 7 | **All branches merged and pushed**: every milestone is merged into `origin/main` by the owner through GitHub pull requests, one per milestone (M1-M2.6 as #2-#7; M3, M3.6, M4 as #8-#10, which carry M3.5 in the stack), with the milestone tags on `origin`. Process rule: the owner merges and pushes `main`; work is never merged into `main` locally and never pushed to it, and each new branch starts from an up-to-date `main` (`git checkout main && git pull --ff-only`). What is left: delete the merged milestone branches (local and remote), and confirm every tag that should exist does (`m4` was never tagged; the measurement milestone has no tag, which is fine) | **DONE** (2026-10-08): merges and pushes done; the merged branches are deleted (only `origin/main` remains on the remote, only `main` locally); `m4-compression-measured` is pushed |
| 8 | **Third-party licence notices shipped** with any binary (`jezek/xgb` BSD-3, `golang.org/x/crypto` and `x/sys` BSD-3, `gopkg.in/yaml.v3` MIT and Apache-2.0, the Go runtime BSD-3): `THIRD_PARTY_LICENSES` in the repo and the tarball | **DONE**: `THIRD_PARTY_LICENSES` is generated by `scripts/gen-third-party.sh`, drift-tested against the real dependency set, and included in every tarball by `scripts/build-release.sh` (and the release script refuses to run without it) |
| 9 | **`clipshare -version`** (version, commit, build date, protocol version) and release build recipe: `CGO_ENABLED=0 go build -trimpath -ldflags "-X ..."`, tarballs for linux/amd64 and linux/arm64 with SHA-256 sums | **DONE**: `-version`, the documented ldflags command (checked by a test against the code), and `scripts/build-release.sh` (tarballs with the licence files and systemd files, `SHA256SUMS`; tested by building both, listing the contents, running the amd64 binary and corrupting a tarball). Publishing is the owner's |
| 10 | **Logout/login and reboot persistence** of the systemd user unit verified once on a real desktop session (manual checklist in the README) | **DONE, tested on GNOME on the owner's machine only** (2026-10-08, by the owner): `install.sh install --generate-password` worked, the unit was `active (running)` with its `Type=notify` status and the secret arrived as a systemd credential; after logout/login it was active with a new `InvocationID`, started after the login; after a reboot it was active with a new `InvocationID` and no ERROR lines in the journal. **`Linger=yes` was set on that account** (the user manager survived the logout; the service still stopped and restarted with the new session, as it is bound to the graphical session). A `Linger=no` system is untested (`STATUS.md`) |
| 11 | **Release notes / CHANGELOG** for v2.0.0 stating scope (this document, sections 1 and 2), the wire version, and the known limits | **DONE** (`CHANGELOG.md`): what works, the breaking changes, known limitations, and what has only been verified on one machine, with Gate A's status stated plainly. Update the "Unreleased" heading and date when the version number is decided (D3) |
| 12 | **Final test pass on the tag commit**: `go test -race ./...` with `CLIPSHARE_REQUIRE_X11=1 CLIPSHARE_REQUIRE_GTK=1`, `go test -race -count=20 ./pkg/sync/...`, `systemd-test.sh`, `sudo scripts/netns-test.sh --negative-control` (owner), fuzz targets for at least half an hour each | **DONE on `ef147bc65fe46d45fce94dcfeb5e18e46a590590` (current `main` = the intended v2.0.0 commit), 2026-10-08, go1.26.0, Ubuntu/GNOME, this one machine:** `go build`, `go vet` and the `gofmt` check clean. `go test -race -count=1 ./...` with `CLIPSHARE_REQUIRE_X11=1 CLIPSHARE_REQUIRE_GTK=1`: every package ok (the e2e package 114 s). `go test -race -count=5 ./test/e2e/` (also with `CLIPSHARE_REQUIRE_BWRAP=1`, so the no-network beacon test really ran): ok, 574 s for the five runs. `go test -race -count=5` and `-count=20` on `./pkg/sync/...`: ok. `systemd-test.sh`: ALL PASSED (the one NOTE is the known one: mount-namespace sandboxing is not effective on this system and is covered by the bubblewrap emulation). Owner, same day, on the PR branch: netns suite, scenarios 1-4 and the negative control, ALL PASSED with `NETNS_REQUIRE_X11=1`. CI on `main` at `ef147bc`: green (run 37793842980). **Fuzz, 32 minutes per target, all six in parallel, 2 workers each, no findings, no crashers, no new files in the repository:** `FuzzParseHeader` 102,201,352 executions (corpus 15); `FuzzReadMessage` 84,209,149 (27); `FuzzOpenPullMessages` 68,886,882 (24); `FuzzParseBeacon` 52,568,958 (440); `FuzzDecrypt` 20,569,713 (8); `FuzzRoundTrip` 8,081,350 (8) (logs in `~/.cache/clipshare-fuzz3`). **Not covered by this pass:** anything needing a second machine (Gate A), and the netns run was on the branch, not on a later docs-only commit. If the tag is made on a commit after `ef147bc`, confirm `git diff --stat ef147bc..<tag commit>` shows documentation only |

Two decisions that must be made before the tag because they cannot be undone after it (they are API, not code):

| # | Decision | Recommendation |
|---|---|---|
| D1 | The deprecated `-password` flag (secret visible in `ps` and shell history) | **DECIDED AND DONE**: removed. Passing it is an error that says what to use. Config validation already refuses a password in YAML |
| D2 | Compression: build it for 2.0 or declare it v2.x | **DECIDED AND DONE (owner, 2026-10-08): post-2.0**, per the M4 measurement (`MEASUREMENTS.md` section 6, `DECISIONS.md`). Nothing to build for the tag |
| D3 | **The version number.** A tag `v1.0.0` ("Initial stable release", 2026-09-30, the original unhardened code at `240fd92`) is already published on `origin`, and this release is incompatible with it (wire protocol, removed flag, key derivation) | **DECIDED by the owner (2026-10-08): `v2.0.0`.** The old tag stays untouched. The GitHub Release for the old tag needs a warning paragraph pointing at v2.0.0 (see `DECISIONS.md`, "Renamed to v2.0.0"). Still the owner's: creating the tag and the release, and the final date in `CHANGELOG.md` |

## 4. Deferred findings: which ones block the tag

Reviewed against `DECISIONS.md` ("Deferred findings") and `STATUS.md` section 3.

**Blocking**

- ~~**B1: beacon send failures are silent**~~ **FIXED** (release prep: a throttled WARN with the broadcast address and the OS error, proven with the real daemon in a network-less namespace; see `DECISIONS.md`). Original finding: **beacon send failures are silent** (`sendBeacon` returns on resolve/send errors with no log). A daemon whose broadcast address is wrong, or
  whose network was down at start, runs and syncs with nobody and says nothing. This is exactly the class the owner ruled a bug in M3.6 ("silent failures are bugs") and
  it is the first thing a new user will hit. Fix: log a throttled WARN with the error and the address (small, testable at daemon level). *Why it blocks:* a release
  whose first-run failure mode is silence contradicts its own stated principle.
- **Gate A (item 1)** blocks by definition: every claim about two machines, including M3.6's acks, was only ever exercised on loopback, in namespaces and with fake peers.

**Block only if the owner does not accept the stated alternative**

- ~~**-password flag (D1)**~~ **DONE**: removed (BREAKING), see `DECISIONS.md`.
- ~~**Logout/login persistence (item 10)**~~ **DONE** (owner, 2026-10-08, GNOME on one machine, `Linger=yes`; `Linger=no` untested).
- **Mount-namespace sandbox directives silently ignored on this class of system**: not a code bug; blocks only through README accuracy (item 3): the README must not claim them enforced everywhere.

**Do not block** (documented limits of the shared-password model or small known gaps; listed in the README or `THREAT_MODEL.md` and accepted)

- No per-device identity, revocation or forward secrecy (the reason Noise_XX is post-2.0); weak passwords are weak (Argon2id with a fixed salt).
- Replay window after a receiver restart (under 60 s); clock skew over 60 s breaks sync (now reported, not silent).
- 30 s hold TTL is a judgement call; one lost copy possible if an own write never produces its selection event within 3 s; GTK rewriting CR/LF; passwords copied from a password manager are synced.
- Watchdog (`WATCHDOG=1`) and refreshing `STATUS=`; coverage upload; arm64 test matrix; other desktops and compositors (documented as untested).
- `clipshared/` empty directory and similar working-tree leftovers (delete before the tag).

## 5. What is left before the tag, and the commands

**Left (nothing else):** (1) **Gate A**: `scripts/lan-test.sh` on two real machines, with PASS on both (item 1; owner). (2) The warning paragraph on the old `v1.0.0` GitHub Release (it was empty on 2026-10-08; text in `DECISIONS.md`, "Renamed to v2.0.0"). (3) One last small PR that records Gate A's result and sets the date in the `CHANGELOG.md` heading (`## [2.0.0] - YYYY-MM-DD`); it must change documentation only, and CI on its merge commit must be green. Then tag that commit. **That PR must also remove every statement that Gate A is not done**, or the release notes (which are the CHANGELOG section, verbatim) will contradict it: the first paragraph and the "Two real machines (Gate A): not done" bullet in `CHANGELOG.md`, the last bullet under "What it does not do" in the README's security model, the Gate A rows in `docs/STATUS.md`, and item 1 and the reminders here. Find them with `grep -rn -i "gate a\|two real machines" README.md CHANGELOG.md docs/`. If Gate A finds problems, nothing is tagged.

```bash
# 0. the warning on the old release (any time; it replaces an empty body)
sed -n 's/^> \(\*\*Warning: do not use this release.*\)$/\1/p' docs/DECISIONS.md > /tmp/v1-warning.md && cat /tmp/v1-warning.md   # check it
gh release edit v1.0.0 --notes-file /tmp/v1-warning.md

# 1. after Gate A passes and the last docs PR is merged and CI is green on main
git checkout main && git pull --ff-only && test -z "$(git status --porcelain)" && git log --oneline -1
git diff --stat ef147bc..HEAD          # documentation only (.md); anything else means re-run the final test pass
gh run list --branch main --limit 1     # must be: completed success, for this commit

# 2. tag (annotated) and push the tag
git tag -a v2.0.0 -m "ClipShare 2.0.0: the first hardened release (incompatible with v1.0.0)"
git push origin v2.0.0

# 3. build the tarballs from the tagged commit and check them
./scripts/build-release.sh v2.0.0 dist
(cd dist && sha256sum -c SHA256SUMS)
tar -xzOf dist/clipshare-v2.0.0-linux-amd64.tar.gz ./clipshare > /tmp/cs && chmod +x /tmp/cs && /tmp/cs -version   # clipshare v2.0.0 (commit <tag commit>, ...)
sed -n '/^## \[2.0.0\]/,$p' CHANGELOG.md | tail -n +2 > dist/RELEASE_NOTES.md

# 4. create the GitHub Release as a DRAFT, read it on GitHub, then publish
gh release create v2.0.0 dist/clipshare-v2.0.0-linux-*.tar.gz dist/SHA256SUMS --title "ClipShare 2.0.0" --notes-file dist/RELEASE_NOTES.md --verify-tag --draft
gh release edit v2.0.0 --draft=false
```

If a step goes wrong after the tag is pushed, do not move or delete the tag: fix forward with `v2.0.1`.
