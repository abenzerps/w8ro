---
title: Files and data
description: See where w8ro stores its binary, service files, and local data.
---

w8ro stores its executable, user-session service files, and local data inside your home directory.

## Installation and service

| Path | Contents |
|---|---|
| `~/.local/bin/w8ro` | Installed executable. |
| `~/Library/LaunchAgents/com.w8ro.gateway.plist` | macOS LaunchAgent. |
| `~/.config/systemd/user/w8ro.service` | Linux systemd user unit. |
| `~/.config/systemd/user/default.target.wants/w8ro.service` | Linux enablement symlink. |
| `~/.local/bin/.w8ro.previous` | Previous binary for rollback. |
| `~/.local/bin/.w8ro.lock` | Installation lock. |
| `~/.local/bin/.w8ro.linger` | Linux `linger` ownership record. |

## Saved data

Local data lives in `~/.w8ro` (`0700` directory, `0600` files):

| File under `~/.w8ro` | Contents |
|---|---|
| `state.json` | Accounts, provider credentials, local keys. |
| `catalog.json` | Saved model snapshots per account. |
| `catalog-provenance.json` | Catalog freshness and provenance metadata. |
| `quota.json` | Saved quota snapshots. |
| `google-gemini-client-presentation-v3.json` | Verified signed compatibility manifest. |
| `product-channel-stable.json`, `product-channel-rc.json` | Verified release channel metadata and floors. |
| `product-channel-check.json` | Last automatic update check timestamp. |
| `update-settings.json` | Background update check preference. |
| `openclaw-runtime.json` | Validated OpenClaw executable paths. |
| `mutation.lock` | Shared local state lock. |

Credentials and refresh tokens in `state.json` are plaintext JSON protected only by ownership and `0700`/`0600` permissions. Same-user processes, admins, offline copies, and backups can read them; exclude `~/.w8ro` from shared backups.

## Tool configuration

Managed setups write a local platform key, never your provider credential:

| Tool | Managed entry |
|---|---|
| [Hermes Agent](tools/hermes-agent.md) | `providers["w8ro.com"]` in `~/.hermes/config.yaml` and/or `config.json`. |
| [OpenClaw](tools/openclaw.md) | `models.providers["w8ro.com"]` in `OPENCLAW_CONFIG_PATH`, `OPENCLAW_STATE_DIR`, or `~/.openclaw/openclaw.json`. |
| [OpenCode](tools/opencode.md) | `providers["w8ro.com"]` in global `opencode.jsonc`/`opencode.json` (`OPENCODE_CONFIG_DIR` or `${XDG_CONFIG_HOME:-~/.config}/opencode`). |

## Shell PATH entries

Installation adds `~/.local/bin` when safe; otherwise it prints manual steps:

- `zsh`: `${ZDOTDIR:-~}/.zshrc`
- `bash`: first existing `~/.bash_profile`, `~/.bash_login`, or `~/.profile` (or `~/.profile`), plus `~/.bashrc`
- `fish`: `${XDG_CONFIG_HOME:-~/.config}/fish/conf.d/w8ro.fish`

See [What is removed](update-and-uninstall.md#what-is-removed) for uninstall cleanup.
