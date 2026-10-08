#!/usr/bin/env python3
"""A genuine GTK 3 clipboard client for the end-to-end tests.

xclip behaves unlike a toolkit application (offered targets, INCR for large data, lazy serialisation of
images), so tests that only use xclip prove little about real desktop apps. This script uses
Gtk.Clipboard, the same API GTK applications use.

  gtkclip.py copy-image FILE      own the clipboard with the image in FILE; print "ready"; serve until killed
  gtkclip.py copy-text FILE       own the clipboard with the text in FILE; print "ready"; serve until killed
  gtkclip.py paste-image          paste an image; print "WIDTHxHEIGHT sha256-of-pixels" (exit 3 if none)
  gtkclip.py paste-text           paste text; print "sha256-of-utf8" (exit 3 if none)
  gtkclip.py describe FILE        print what paste-image would print for the image in FILE
  gtkclip.py targets              print the targets the current owner offers, one per line
  gtkclip.py manager              behave like a clipboard manager: whenever another client copies text, read it
                                  and take ownership of the clipboard with the same text; print "ready"
"""
import hashlib
import signal
import sys

import gi

gi.require_version("Gtk", "3.0")
gi.require_version("Gdk", "3.0")
gi.require_version("GdkPixbuf", "2.0")
from gi.repository import Gdk, GdkPixbuf, GLib, Gtk  # noqa: E402


def clip():
    return Gtk.Clipboard.get(Gdk.SELECTION_CLIPBOARD)


def describe(pixbuf):
    # Compare decoded pixels, not file bytes: a toolkit re-encodes images when it serves them.
    h = hashlib.sha256(pixbuf.get_pixels()).hexdigest()
    return "%dx%d %d %s" % (pixbuf.get_width(), pixbuf.get_height(), pixbuf.get_n_channels(), h)


def serve():
    print("ready", flush=True)
    signal.signal(signal.SIGTERM, lambda *_: Gtk.main_quit())
    GLib.timeout_add_seconds(300, Gtk.main_quit)  # never outlive a forgotten test
    Gtk.main()


def main(argv):
    mode = argv[1]

    if mode == "describe":
        print(describe(GdkPixbuf.Pixbuf.new_from_file(argv[2])))
    elif mode == "copy-image":
        clip().set_image(GdkPixbuf.Pixbuf.new_from_file(argv[2]))
        serve()
    elif mode == "copy-text":
        with open(argv[2], encoding="utf-8") as f:
            clip().set_text(f.read(), -1)
        serve()
    elif mode == "paste-image":
        pb = clip().wait_for_image()
        if pb is None:
            return 3
        print(describe(pb))
    elif mode == "paste-text":
        t = clip().wait_for_text()
        if t is None:
            return 3
        print(hashlib.sha256(t.encode("utf-8")).hexdigest())
    elif mode == "manager":
        c = clip()
        state = {"busy": False}

        def on_change(_clipboard, _event):
            # Gtk.Clipboard.get_owner() is None when the owner is another process.
            if state["busy"] or c.get_owner() is not None:
                return
            text = c.wait_for_text()
            if text is None:
                return
            state["busy"] = True
            c.set_text(text, -1)  # re-assert ownership with the same content, as managers do
            c.store()
            GLib.idle_add(lambda: state.update(busy=False))

        c.connect("owner-change", on_change)
        serve()
    elif mode == "targets":
        ok, atoms = clip().wait_for_targets()
        if not ok:
            return 3
        for a in atoms:
            print(a.name())
    else:
        print(__doc__)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
