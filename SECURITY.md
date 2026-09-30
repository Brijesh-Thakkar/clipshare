# Security Policy

## Supported versions

ClipShare is pre-1.0. Only the latest commit on `main` is supported.

## Reporting a vulnerability

**Please do not open a public issue for security problems.**

Report privately through GitHub's private vulnerability reporting:
<https://github.com/Brijesh-Thakkar/clipshare/security/advisories/new>
(repository **Security** tab → **Report a vulnerability**).

<!-- MAINTAINER TODO: confirm private vulnerability reporting is enabled in
     the repository settings (Settings → Code security), or replace the link
     above with a monitored contact address. -->

Please include:

- what you found and its impact,
- steps or a proof of concept to reproduce (a failing Go test is ideal),
- the commit you tested and your OS / Go version.

Do **not** include real clipboard contents or real passwords in reports.

## What to expect

This is a small personal project maintained on a best-effort basis. You can
expect an acknowledgement within about a week and a fix or a clear decision
within about 90 days, and credit in the fix commit if you want it.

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
