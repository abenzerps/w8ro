---
title: Terminal interface
description: Navigate the interactive terminal interface, screens, and shortcuts.
---

Run `w8ro` in an interactive terminal to open the terminal interface. Outside an interactive terminal, `w8ro` prints CLI help.

## Navigate the main menu

The header shows the API address, service status, and routing availability:

| Entry | Opens |
|---|---|
| `Add Account` | Interactive account sign-in. |
| `Manage Accounts` | Account list and actions ([Accounts](accounts.md)). |
| `Models` | Model list, search, and refresh ([Models](models.md)). |
| `Quota Status` | Saved quota and refresh ([Quota](quota.md)). |
| `Platforms` | Supported tool connections. |
| `API Keys` | Local keys ([API keys](api-keys.md)). |
| `Service` | Background service control ([Service](service.md)). |
| `System` | `Diagnostics`, `Gateway Status`, `About`, or `Continue Setup`. |
| `Exit` | Closes the interface. |

`Continue Setup` appears in `System` only while setup is incomplete and opens the next needed screen.

## Use keyboard shortcuts

- `Up`/`Down` or `w`/`s`: move selection.
- `Enter`: open screen or run action.
- `Esc`: return to the main menu (from platform details and `API Keys` sub-flows, returns one level first).
- `q`: go back, or quit from the main menu.
- `?`: toggle keyboard help.
- `PgUp`/`PgDn`, `Home`/`End`: scroll details or help.
- `Tab`: switch focus between the main menu and an open context or help pane when scrollable (or on narrow screens).
- `r`: `Reload` on `Manage Accounts`, `Account Detail`, and `API Keys`.

## Search models

In `Models`, press `/` to filter by text. Use `Up`/`Down` to select, `Enter` for details, or `Esc` to clear.

## Confirm actions and copy values

`Add Account` shows the risk notice and connection steps with `Continue` and `Back`; `Sign In Again` in `Manage Accounts` starts sign-in directly. Other mutating actions show a confirmation screen defaulting to `Cancel`.

Press `c` during sign-in to copy the authorization link, or in `API Keys` to copy a newly created one-time key before leaving.

On Linux Wayland sessions (whenever `WAYLAND_DISPLAY` is set and non-empty, including over SSH), copying requires `wl-clipboard` (`sudo apt install wl-clipboard`); if it is not installed, terminal copy (OSC 52) is not attempted. On Linux X11 or if the local clipboard fails, w8ro sends a terminal copy request (OSC 52).

If pasting fails, save the value shown on screen before leaving.
