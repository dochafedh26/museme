# Screenshots — shot list

No screenshots are committed yet: they must be captured from a real
install (clean VM test), never mocked up. Capture at 100% and 150% DPI,
dark desktop background, no personal data visible (use a test workspace
and a throwaway pairing).

| File | Shot | How to capture |
|---|---|---|
| `setup-welcome.png` | Setup wizard welcome page | Run Setup on clean VM, first page |
| `setup-checks-tailscale.png` | Checks page with "Install Tailscale for me" | VM without Tailscale installed |
| `setup-folder.png` | Shared-folder picker page | Wizard folder step, default path |
| `setup-done.png` | Done page with pairing instructions | End of successful install |
| `tray-menu.png` | Tray menu (pair, pause, control toggle, updates, revoke) | Right-click tray icon, menu open |
| `pairing-code.png` | "Pair a Muse" code card | Tray → Pair a Muse (blur/regenerate code after) |
| `pairing-confirm.png` | Pairing confirmation card with key fingerprint | Pair from client, capture before clicking |
| `consent-card.png` | Consent popup for sensitive exec | Trigger a delete via client |
| `consent-elevated.png` | Elevated-exec consent card (red accent) | Trigger exec-elevated |
| `control-overlay.png` | Red frame + pill + Stop during control | Start control session, photograph screen (overlay is excluded from screenshots — use a phone photo or VM host capture) |
| `update-card.png` | Update consent card with version + hash | Point tray at a test release, Check for updates |

Capture tool: Windows Snipping Tool (Win+Shift+S) inside the VM, or the
VirtualBox host screenshot for the overlay shot. Save PNG, trim to the
window plus a small margin, keep each file under ~500 KB. Then replace
the placeholders in the top-level README Screenshots section.
