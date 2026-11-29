---
title: Update and uninstall
description: Check for updates, upgrade, roll back, or remove w8ro cleanly.
---

Check for releases, upgrade, roll back, or remove w8ro with [`w8ro update`](cli.md#update) and [`w8ro uninstall`](cli.md#uninstall).

| Command | Network | Changes | Service |
|---|---|---|---|
| `w8ro update --check` | Yes | None | Unchanged |
| `w8ro update` | Yes | Binary | Restarts |
| `w8ro update --rollback` | No | Binary | Restarts |
| `w8ro uninstall` | No | Binary, service, PATH, optional data | Stops and removes |

## Check for updates

```sh
w8ro update --check
```

This compares your version with the release channel without changing files or the service. The gateway also checks about once a day and shows a notice in the [terminal interface](terminal-interface.md) without auto-installing; dev builds skip checks.

## Change background update checks

Background checks are on by default:

```sh
w8ro update --background-check=off
w8ro update --background-check=on
```

This saves your choice in `~/.w8ro/update-settings.json`, which the gateway reads within one hour. Turning checks off stops automatic release checks; manual `w8ro update` / `--check` and compatibility checks continue independently.

View status under `Updates` in `w8ro doctor` or `System` → `Diagnostics`. An invalid, unsafe, or unreadable setting disables checks; run `--background-check=on` (or `off`) to reset an invalid file.

## Update

```sh
w8ro update
```

This verifies the signed release channel and binary size/SHA-256, then updates `~/.local/bin/w8ro` without prompting. Updating restarts a running background service, which can interrupt active requests (up to a five-second shutdown window).

## Roll back

```sh
w8ro update --rollback
```

This restores the previous local binary offline without pinning the version, so `w8ro update` can upgrade later. Rolling back also restarts a running background service and can interrupt active requests.

## Uninstall

```sh
w8ro uninstall
```

Uninstall asks whether to disconnect tools when connections exist (default: yes) and whether to delete `~/.w8ro` when saved data exists (default: no).

Non-interactive options:

```sh
w8ro uninstall --yes
w8ro uninstall --yes --keep-connections
w8ro uninstall --yes --purge
```

`--yes` uses the defaults (disconnects tools, keeps `~/.w8ro`); `--keep-connections` preserves tool configs; `--purge` deletes `~/.w8ro` (pair with `--yes` outside a terminal).

### What is removed

Uninstall removes the background service, unchanged `w8ro` PATH entries, lock and rollback files, and `~/.local/bin/w8ro`. On Linux, it disables `linger` only when its saved record matches the current user setting.

Purge deletes `~/.w8ro` only after verifying safe permissions, no foreign files, and a stopped gateway. If a final purge check fails, tool disconnection and service removal may already have completed. Deleting local data does not revoke Google access ([Revoke Google access](compatibility.md#revoke-google-access)); see [Files and data](files.md) for all paths.
