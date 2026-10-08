# Contributing to ClipShare

Thank you for helping. ClipShare is a small project with unusually strict engineering rules, because it handles clipboard contents (often secrets) from a hostile network. Please read this once; it is
short. Be kind: everyone taking part is bound by the [Code of Conduct](CODE_OF_CONDUCT.md). To report a **vulnerability**, do not open an issue: follow [`SECURITY.md`](SECURITY.md).

## Where things are

`README.md` (what it does, flags, install), `docs/WIRE.md` (the wire protocol), `docs/THREAT_MODEL.md` (what is and is not protected), `docs/DECISIONS.md` (the append-only log of every design
decision and why), `docs/STATUS.md` (current state, standing rules, what is unverified), `docs/RELEASE-SCOPE.md` (what v2.0.0 is and is not), `docs/MEASUREMENTS.md` (numbers, with conditions).
Code: `cmd/clipshare` (the daemon), `pkg/*` (clipboard, config, crypto, discovery, protocol, sdnotify, secret, sync, transport, wire), `internal/xtest` (test-only X11 clients), `test/e2e` (daemon-level tests).

## Build and run the tests

You need Go 1.25 or newer. The build is CGO-free.

```bash
go build ./...
go vet ./...
test -z "$(gofmt -l .)"
go test -race ./...
```

The end-to-end tests start real daemons against private X servers and use the real `xclip` and a real GTK program, so install `xclip`, `xvfb`, `python3-gi` and `gir1.2-gtk-3.0`
(`sudo apt install xclip xvfb python3-gi gir1.2-gtk-3.0`). Without them those tests **skip**; set `CLIPSHARE_REQUIRE_X11=1 CLIPSHARE_REQUIRE_GTK=1` to make a missing tool a failure (CI does).
`CLIPSHARE_REQUIRE_BWRAP=1` does the same for the one test that needs bubblewrap. No test may ever touch your real clipboard: they pin a private display, and a test that launches the daemon must pin every
environment variable that selects a real resource.

Other checks (run the ones your change can affect):

| What | Command | Notes |
|---|---|---|
| A flaky test hunt | `go test -race -count=20 ./pkg/sync/...` | must be stable |
| systemd unit | `./deployments/systemd/systemd-test.sh` | real user systemd + a private Xvfb; needs a built `bin/clipshare` |
| Two real network stacks | `sudo ./scripts/netns-test.sh --negative-control` | root, network namespaces; the negative control proves the harness can fail |
| The two-machine test | `./scripts/lan-test.sh` | needs TWO machines (Gate A); `./scripts/lan-test-selfcheck.sh` checks the script on one host |
| Fuzzing | `go test ./pkg/protocol -run '^$' -fuzz FuzzReadMessage -fuzztime 60s` | targets are listed in the README |
| Measurements | `CLIPSHARE_MEASURE=1 go test ./test/e2e -run Measure -v`, `benchmarks/` | numbers go in `docs/MEASUREMENTS.md` with their conditions |

## The rules (they come from bugs we actually had)

1. **Never log clipboard contents, passwords or keys**, at any level: sizes, formats, peer addresses and reasons only. A test enforces this; do not weaken it.
2. **Never invent cryptography.** The standard library and `golang.org/x/crypto`, used as documented. Cryptographic changes need a written argument in `docs/DECISIONS.md`.
3. **Every LAN peer is hostile.** Discovery is not authentication. Validate every length before allocating; buffers grow with the bytes actually received. New parsers get a fuzz target.
4. **Silent failures are bugs.** The daemon has no UI: a log line is the only channel the user has. Anything that discards, refuses or skips a copy, or lets a sender think a copy arrived when it did not,
   must say so at a level seen by default (WARN for something to act on, INFO for something expected), with the reason and what to do, and a test must show the line appears.
5. **Cross-process claims need cross-process proof.** If your change is about what the daemon sends, what a peer receives, what a flag changes on the wire, or whether a service starts, a unit test is not
   evidence: add a daemon-level test in `test/e2e`.
6. **Never assert an absence after a sleep.** Wait for an observed event that proves the input was processed (add one if the code emits none), or use an ordering argument.
7. **Prove a test can fail.** Write the failing test first where practical, and for tests that guard something, break the code (a "mutant"), show that the mutant **compiled** and that the test failed **by name**, and say so
   in the commit message. A build error is not evidence; neither is `ok` after a filtered grep.
8. Wrap errors with context, honour `context.Context` everywhere, and let no goroutine outlive its context.
9. **Dependencies**: avoid them. A new one needs a reason in the commit body (why the standard library or `x/crypto` was not enough), a licence compatible with MIT distribution, and a new entry in
   `scripts/gen-third-party.sh` (the generator refuses unknown modules; `THIRD_PARTY_LICENSES` is test-checked). The build stays CGO-free.
10. **Say "unverified" instead of ticking green.** Report what was accepted separately from what was enforced and from what was tested on real hardware.

## Commits

* [Conventional Commits](https://www.conventionalcommits.org): `feat`, `fix`, `security`, `test`, `docs`, `chore`, `perf`, with `!` for a breaking change (`feat(cmd)!: ...`).
* **One logical change per commit.** The body explains **why** (the problem, what was wrong before, why this fix), not what the diff already shows. For a security fix: the threat, what an attacker could do before, why the fix closes it.
* `go build ./... && go vet ./... && gofmt && go test -race ./...` must be green **before every commit**. Do not commit a red tree. Do not delete or rewrite a passing test to make something pass; a genuinely wrong test is fixed in its own commit with an explanation.
* **Breaking changes** (flags, config keys, the wire format) are called out as BREAKING in the commit and in `docs/DECISIONS.md`, and in `CHANGELOG.md`.
* Keep the documentation in sync with the code in the same change. The README's flag table, defaults and build command are checked against the code by tests; derive README claims from `clipshare -h`, never from memory.
* A decision worth remembering goes in `docs/DECISIONS.md` (append-only: context, options, decision, why, consequences). A bug you find but do not fix goes under "Deferred findings" there.

## Pull requests

1. Open an issue first for anything bigger than a small fix, so the direction can be agreed before you spend the time.
2. Branch from an up-to-date `main` (`git checkout main && git pull --ff-only`), one topic per branch and per pull request. Do not push to `main`; the maintainer merges pull requests.
3. CI must be green: formatting, `go vet`, build, `go test -race ./...` (with the X11 and GTK prerequisites required; the bubblewrap-based test runs only where bubblewrap is installed, which CI does not do), linux/amd64 and linux/arm64 cross-compilation, and the network-namespace test.
4. Describe what changed and why, what you ran, and what you could **not** verify (a different desktop, real hardware). Review comments are about the change, never the person.
5. Protocol changes (anything in `docs/WIRE.md`) need an explicit compatibility argument: v2.x speaks wire protocol version 3, and an incompatible change needs a new version and a major release.

## Reporting bugs

Include the output of `clipshare -version`, your distribution and desktop session type (`echo $XDG_SESSION_TYPE`), the daemon log at `-log-level debug` (it never contains clipboard content, but check before
pasting), and whether it happens with `-clipboard-backend xclip`. For anything that looks like a security problem, use [`SECURITY.md`](SECURITY.md) instead.
