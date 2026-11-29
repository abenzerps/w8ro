---
title: API keys
description: Create, list, and delete local API keys for tools and scripts.
---

Manage local gateway keys with [`w8ro api-key`](cli.md#api-key) or `API Keys` ([Terminal interface](terminal-interface.md)).

## Create a key

```sh
w8ro api-key create --name quick-start
```

The full key is shown once and cannot be retrieved later. Save it before leaving; if `c` in `API Keys` cannot confirm clipboard copy or pasting fails, record the value shown on screen instead.

Outside an interactive terminal (scripts or pipes), pass `--show-key`:

```sh
w8ro api-key create --name quick-start --show-key
```

General keys work without connecting a supported tool, do not expire, and have no custom scopes or secret import.

## List keys

```sh
w8ro api-key list
w8ro api-key list --json
```

This prints key IDs, names, and creation timestamps without secrets.

## Delete a key

Pass a `<key-id>` from `w8ro api-key list`:

```sh
w8ro api-key delete <key-id>
```

Creating or deleting keys takes effect immediately without restarting; requests already authorized before deletion can finish ([Local API](api.md)).

### Key types

- **General API keys**: created by you for scripts, `curl`, or other clients.
- **Platform keys**: created automatically for connected tools.
- **Local management key**: private on-disk key for CLI and terminal interface control; rejected on `/v1`.
