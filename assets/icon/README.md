# MuseME icon

Original brand mark: a bold geometric **M** whose two top vertices are
connection nodes (white-cored rings) joined by a faint bridge arc —
Muse + ME, two ends personally linked. Blue→cyan gradient (consent-card
accent `#0A84FF` family) on a dark navy rounded square. Designed to stay
readable at 16 px tray size; not derived from any Meta/Muse logo.

- `museme.svg` — vector master
- `museme-<size>.png` — 16…1024 px renders
- `museme.ico` — Windows multi-size icon (embedded in agent/tray/setup
  exes as resource 1; tray loads it at runtime)
- `museme-warning.ico` — amber/red variant, tray resource 2, shown while
  screen control is active
- `museme-mono-512.png` — monochrome silhouette (Android themed icon /
  notification)

Regenerate: `python3 scripts/generate-icon.py` (Pillow).
Windows `.syso` resources: `scripts/build-icon-resources.sh` (windres).
