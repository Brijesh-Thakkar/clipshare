# Security Policy

## Supported versions

Only the latest release and the current `main` are supported. Security fixes land on `main` and in the next release.

## Reporting a vulnerability

**Please do not post vulnerability details in a public issue, pull request or discussion.**

Use GitHub's private vulnerability reporting: on the repository page open the **Security** tab and choose **Report a vulnerability**
(direct link: <https://github.com/Brijesh-Thakkar/clipshare/security/advisories/new>). The report is visible only to you and the
maintainer, and the fix can be prepared and disclosed through the same advisory.

Please include in the private report:

- what you found and its impact,
- steps or a proof of concept to reproduce (a failing Go test is ideal),
- the commit you tested and your OS / Go version.

Do **not** include real clipboard contents or real passwords in reports.

## What to expect

This is a small personal project maintained on a best-effort basis, with no
formal response-time guarantee. The goal is to acknowledge a report within about
a week and to reach a fix or a clear decision within about 90 days; you will be
credited in the fix commit if you want it.

## Scope

In scope: the daemon's network handling (TCP frames, UDP beacons), the
cryptographic construction, secret handling, and denial of service by a
LAN neighbour.

Read [`docs/THREAT_MODEL.md`](docs/THREAT_MODEL.md) first: several properties
are **known and documented limitations** of the shared-password model
(no per-device identity or revocation, no forward secrecy, a fixed Argon2id
salt, a 60-second replay window after a receiver restart) and are not
vulnerabilities by themselves. Reports that show a way to break something the
threat model says *is* protected are the most valuable.

Out of scope: attacks needing the password, local access as the same user,
X11's own clipboard exposure, and physical access.
