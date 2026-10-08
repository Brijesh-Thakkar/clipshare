#!/usr/bin/env bash
# Builds the payload files for the compression measurement (see docs/MEASUREMENTS.md section 6) in a directory you name.
#   ./benchmarks/compress/prepare.sh /path/to/empty-dir
# Every payload comes from files already on a typical Linux desktop (licences, the Go standard library, installed HTML and JSON
# documentation, system wallpapers); the UI screenshot is rendered here with GTK on a private Xvfb. Nothing of the user's is read.
set -euo pipefail
out="${1:?usage: prepare.sh OUTPUT-DIR}"
mkdir -p "$out"
GOROOT="$(go env GOROOT)"

take() { # <dest> <max-bytes> <files...>: concatenate files until max-bytes
  local dest="$1" max="$2"; shift 2
  : > "$dest"
  for f in "$@"; do
    [ -f "$f" ] || continue
    cat "$f" >> "$dest"
    [ "$(stat -c %s "$dest")" -ge "$max" ] && break
  done
  head -c "$max" "$dest" > "$dest.tmp" && mv "$dest.tmp" "$dest"
}

# plain text: English prose (licences and package copyright notices), a short note, a page, a long document
take "$out/text-1KiB.txt"  1024    /usr/share/common-licenses/GPL-3
take "$out/text-64KiB.txt" 65536   /usr/share/common-licenses/* /usr/share/doc/*/copyright
take "$out/text-1MiB.txt"  1048576 /usr/share/common-licenses/* /usr/share/doc/*/copyright

# source code: Go standard library (not tests)
take "$out/code-8KiB.go"  8192    "$GOROOT"/src/net/http/server.go
take "$out/code-64KiB.go" 65536   "$GOROOT"/src/net/http/*.go
take "$out/code-1MiB.go"  1048576 "$GOROOT"/src/net/http/*.go "$GOROOT"/src/go/types/*.go "$GOROOT"/src/runtime/*.go

# HTML / rich text: installed documentation pages
take "$out/html-64KiB.html" 65536  /usr/share/doc/ninja-build/manual.html
take "$out/html-1MiB.html"  1048576 /usr/share/code/LICENSES.chromium.html /usr/share/texlive/doc.html /usr/share/doc/ninja-build/manual.html

# JSON
take "$out/json-64KiB.json" 65536  /usr/share/iso-codes/json/iso_3166-2.json
take "$out/json-1MiB.json"  1048576 /usr/share/iso-codes/json/iso_639-3.json /usr/share/iso-codes/json/iso_3166-2.json

python3 -I - "$out" <<'PY'
import os, sys
from PIL import Image
out = sys.argv[1]
bg = "/usr/share/backgrounds"

# photographic PNG: crops of real photographs, as a clipboard "copy image" would carry
for name, src, box in [("photo-1600x1000.png", "mendhak-Red_Acer.jpg", None),
                       ("photo-800x500.png", "mizuno-as-Winter_Grand_Triangle.jpg", None)]:
    im = Image.open(os.path.join(bg, src)).convert("RGB")
    w, h = (1600, 1000) if "1600" in name else (800, 500)
    im.thumbnail((w * 2, h * 2))
    im = im.crop((0, 0, min(w, im.width), min(h, im.height)))
    im.save(os.path.join(out, name), "PNG")

# flat-colour artwork (vector style) at 1920x1080
Image.open(os.path.join(bg, "endycal-Flying_Boxes_Dark.png")).convert("RGB").resize((1920, 1080)).save(os.path.join(out, "flat-art-1920x1080.png"), "PNG")
PY

# UI screenshot: a GTK window (labels, buttons, entries, a text view) rendered on a private Xvfb and captured as the toolkit would
disp="$(mktemp)"
Xvfb -displayfd 3 -nolisten tcp -screen 0 2560x1440x24 3>"$disp" >/dev/null 2>&1 &
xvfb=$!
trap 'kill $xvfb 2>/dev/null || true; rm -f "$disp"' EXIT
for _ in $(seq 50); do [ -s "$disp" ] && break; sleep 0.1; done
GOROOT_SRC="$GOROOT/src" DISPLAY=":$(head -1 "$disp")" GDK_BACKEND=x11 NO_AT_BRIDGE=1 python3 -I - "$out" <<'PY'
import sys, gi
gi.require_version("Gtk", "3.0"); gi.require_version("Gdk", "3.0")
from gi.repository import Gtk, Gdk, GLib
out = sys.argv[1]
win = Gtk.Window(title="Settings"); win.set_default_size(1280, 800)
box = Gtk.Box(orientation=Gtk.Orientation.VERTICAL, spacing=8, margin=16); win.add(box)
for i in range(14):
    row = Gtk.Box(spacing=8)
    row.pack_start(Gtk.Label(label="Preference number %d" % i, xalign=0), True, True, 0)
    e = Gtk.Entry(); e.set_text("value %d" % i); row.pack_start(e, False, False, 0)
    row.pack_start(Gtk.Button(label="Apply"), False, False, 0)
    row.pack_start(Gtk.Switch(), False, False, 0)
    box.pack_start(row, False, False, 0)
tv = Gtk.TextView(); tv.get_buffer().set_text("The quick brown fox jumps over the lazy dog.\n" * 12); box.pack_start(tv, True, True, 0)
win.show_all()
def shot():
    w = win.get_window()
    pb = Gdk.pixbuf_get_from_window(w, 0, 0, w.get_width(), w.get_height())
    pb.savev(out + "/ui-screenshot.png", "png", [], [])
    win.destroy(); Gtk.main_quit(); return False
GLib.timeout_add(800, shot)
Gtk.main()

# a larger, text-heavy window (a code editor at 2560x1440), the "screenshot of my work" case
import glob, os
src = open(glob.glob(os.environ.get("GOROOT_SRC", "/usr/lib/go-1.26/src") + "/net/http/server.go")[0]).read().splitlines()[400:520]
win2 = Gtk.Window(title="editor"); win2.set_default_size(2560, 1440)
tv2 = Gtk.TextView(); tv2.set_monospace(True)
tv2.get_buffer().set_text("\n".join(src))
sw = Gtk.ScrolledWindow(); sw.add(tv2); win2.add(sw); win2.show_all()
def shot2():
    w = win2.get_window()
    pb = Gdk.pixbuf_get_from_window(w, 0, 0, w.get_width(), w.get_height())
    pb.savev(out + "/ui-editor-2560x1440.png", "png", [], [])
    Gtk.main_quit(); return False
GLib.timeout_add(1000, shot2)
Gtk.main()
PY

# the same screenshot as a LESS efficient encoder would write it (some applications use the fastest zlib level)
python3 -I - "$out" <<'PY'
import sys
from PIL import Image
out = sys.argv[1]
im = Image.open(out + "/ui-screenshot.png")
im.save(out + "/ui-screenshot-fastpng.png", "PNG", compress_level=1)
im.save(out + "/ui-screenshot-optimised.png", "PNG", optimize=True)
PY
ls -l "$out"
