# Testing against real desktop applications

`xclip` was both producer and consumer for the first three milestones. That is a closed loop: it shares the
daemon's assumptions and proves little about GTK, Qt, browsers or clipboard managers. This document says what could
break, what is now automated, and gives the manual checklist for what cannot be.

## What could break, concretely

| Risk | Why a real application differs from xclip | Status |
|---|---|---|
| **Target negotiation** | Toolkits offer 15-25 targets (GTK image: `image/png`, `image/bmp`, `image/jpeg`, `image/tiff`, `image/x-icon`, ...; text: `UTF8_STRING`, `text/plain;charset=utf-8`, `STRING`, `TEXT`, `COMPOUND_TEXT`) and answer `TARGETS` lazily. The daemon asks `TARGETS`, prefers `image/png`, then `UTF8_STRING`. | **Automated** with GTK 3 (`TestGTKApplicationsExchangeImagesAndTextThroughTwoDaemons`). Qt and browsers: manual. |
| **INCR transfers** | Selections larger than the X server's maximum request size (about 256 KiB without BIG-REQUESTS; applications use it earlier) are sent in chunks (ICCCM 2.7.2). The daemon never speaks X11 selection protocol for data: `xclip` does, in both directions. | **Automated and observed**: a hand-written owner/requestor (`internal/xtest`) forces INCR; GTK serves a 2.9 MB image by INCR; `xclip` as owner was observed answering by INCR for a 6 MiB write. |
| **A stalled owner** | An application that starts INCR and hangs would block `xclip`, and with it the watcher. | **Found and fixed** (20 s bound per xclip run); proven at daemon level. |
| **Image format variants** | Some owners offer an image only as BMP, JPEG, TIFF or `application/x-qt-image`, not PNG. | **Not synced, by design** (only PNG and text are carried). Automated: such a copy is ignored, produces no warning, and does not block the next copy. See "Known limitations" below. |
| **TIMESTAMP** | `xclip` offers it, GTK offers it, some owners do not. The daemon does not use `TIMESTAMP`: change detection is XFixes selection-owner events, with polling as fallback. | Nothing to break in the daemon; the target is never requested. |
| **Clipboard managers** | They take ownership with the same content whenever something is copied, producing owner events for content the daemon already has; two machines each running one could ping-pong. | **Automated** with a GTK program that behaves like a manager: one copy causes exactly one send (44 sends with the echo suppression disabled). |
| **Text normalisation** | GTK rewrites every CR and CRLF to LF when it serves text. | Observed (toolkit behaviour, not ClipShare). Text with CRs copied from a GTK application arrives with LFs. |
| **Rich/HTML content** | Browsers offer `text/html` plus text. | Only the plain-text target is carried; HTML formatting is dropped (format id reserved, unsupported). |
| **Wayland-native applications** | They own the Wayland clipboard; XWayland bridges it to X11 only after a compositor-specific delay and not always for large data. | Untested (no Wayland backend). Manual. |
| **Password managers** | They set the clipboard and clear it after N seconds, possibly with a hint (`x-kde-passwordManagerHint`) asking clipboard tools not to record it. | ClipShare does NOT honour that hint: a copied password is sent to every peer. Manual check; see `THREAT_MODEL.md`. |

## What is automated

Run `go test ./test/e2e` with Xvfb, xclip, python3 and PyGObject (GTK 3) installed (`CLIPSHARE_REQUIRE_X11=1`,
`CLIPSHARE_REQUIRE_GTK=1` make a missing tool a failure; CI sets both):

- `TestGTKApplicationsExchangeImagesAndTextThroughTwoDaemons` - GTK producer on machine A, GTK consumer on machine B and the
  reverse, a ~2.9 MB image, then non-ASCII text and 1 MiB of text, inline and announce/fetch.
- `TestClipboardManagersDoNotCauseAPingPong` - two GTK "managers" re-asserting ownership.
- `TestDaemonSyncsALargeImageServedByIncr`, `TestDaemonRecoversFromAnOwnerThatStallsMidTransfer`,
  `TestImageOnlyInAnUnsupportedFormatIsIgnoredAndDoesNotBlockLaterCopies`.
- `pkg/clipboard/x11`: INCR read of 6 MiB from a foreign owner, paste of a 6 MiB write by a foreign requestor, size cap during INCR,
  stalled owner bounded by the backend's timeout.

Not automatable here: Qt (no Qt bindings installed on the dev machine), browsers (need a user gesture and a real session),
Wayland-native clients, a real clipboard-manager daemon, real screenshots.

## Manual checklist (do this on a real desktop, two machines or one machine plus the other as peer)

Run `./scripts/lan-test.sh` first so the basic path is known good. Then, with the daemon running at debug level on both,
and after EACH action below look at the receiving machine's daemon log (`./scripts/lan-test.sh report`) and clipboard:

1. **Firefox**: right-click an image > *Copy Image*; paste into an image editor (GIMP, Krita, LibreOffice Draw) on the other
   machine. Look for: it arrives, same dimensions, daemon logs `type=clip` or `type=ref` with `format=2` (PNG). Then select text on a
   page > Ctrl+C: plain text arrives (formatting is dropped: expected).
2. **Chromium/Chrome**: the same two actions. Chrome sometimes offers the image only on request; if nothing arrives, run
   `xclip -selection clipboard -t TARGETS -o` right after copying and note which `image/*` targets it offers.
3. **GNOME**: take a screenshot with *Ctrl+Shift+PrintScreen* (to clipboard); paste on the other machine. This is typically a large
   PNG (several MB on a high-resolution screen): look for `type=ref` in the log, a ~2 s delay (the settle time), then `event=applied`.
4. **Qt application** (Kate, KolourPaint, Spectacle, Qt Creator): copy text with accents/CJK, and copy an image or a screenshot
   (Spectacle: *Copy to Clipboard*). Look for the same as above. Qt may offer `application/x-qt-image` only: then nothing
   arrives (known limitation); record the target list.
5. **LibreOffice**: copy a cell range and a drawn shape; only the plain text of the range arrives. The image of a shape
   may arrive as PNG or not at all; record which.
6. **Terminal**: select text with the mouse (PRIMARY selection) - it must NOT sync (only CLIPBOARD does). Ctrl+Shift+C then does.
7. **Clipboard manager** (GNOME's built-in history extension, CopyQ, Klipper): enable it on BOTH machines, copy one thing, then check
   `report`: the number of `sent encrypted clipboard item` lines must grow by 1-2, not keep growing. A steady stream is a ping-pong:
   capture the log and the manager's name.
8. **Password manager** (KeePassXC, Bitwarden): copy a password; it WILL be sent to the peer (the daemon does not honour
   the "do not record" hint). Confirm, and decide whether you can live with it.
9. **Large copy**: copy more than `max-payload-size` (default about 10 MB; e.g. a 4K screenshot, or `seq 1 2000000 | xclip -selection clipboard`):
   it is NOT synced and, today, **nothing is logged** (the engine swallows clipboard read errors; papercut, see DECISIONS.md). Check that
   the next, smaller copy still works.
10. **Wayland session** (GNOME on Wayland, KDE, sway): copy from a *native* Wayland application (GNOME Text Editor) and from an
    XWayland application (xterm, Chromium with `--ozone-platform=x11`): record which reach the daemon at all.

Record for each: application and version, session type (`echo $XDG_SESSION_TYPE`), whether it arrived, the target list
(`xclip -selection clipboard -t TARGETS -o`), and any daemon WARN lines. Send those to the maintainer; failures here become test
cases (the GTK program in `test/e2e/testdata/gtkclip.py` is the template for modelling an application's behaviour).

## Known limitations found while doing this

- An image offered only as BMP/JPEG/TIFF/Qt-native is **not synced and nothing is logged** (papercut: the user cannot tell why).
  A future change could log once at INFO ("the clipboard holds only image/bmp, which ClipShare cannot carry") or convert to PNG.
- GTK normalises CR/CRLF to LF in text it serves (not ours, but visible end to end).
- A copied password is synced like any other text (no honouring of password-manager hints).
- A copy larger than `max-payload-size` is silently not synced (verified with a real daemon: no log line at debug level). Large
  screenshots (4K PNG, 10+ MB) hit this.
