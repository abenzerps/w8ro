---
title: OpenCode
description: Connect and manage OpenCode with the local w8ro gateway.
---

Connect OpenCode via `Platforms` ([Terminal interface](../terminal-interface.md)) or [`w8ro platform`](../cli.md#platform).

## Requirements

- OpenCode 2, the current release from [opencode.ai](https://opencode.ai). OpenCode 1 does not read the provider that setup writes.
- A saved model list from a ready account ([Models](../models.md)).
- Setup edits only your global OpenCode config (`opencode.jsonc` or `opencode.json`); project, environment, and managed overrides are not inspected.

## Connect

```sh
w8ro platform setup opencode
```

This writes `providers["w8ro.com"]` to your global OpenCode config (creating `opencode.jsonc` if missing; see [Tool configuration](../files.md#tool-configuration)), keeping all other bytes and comments intact. Prompt, workspace, and identity files are untouched, and the gateway refreshes the model list hourly when healthy.

## Check

```sh
w8ro platform status opencode
w8ro platform status opencode --json
```

This checks health and model-list status offline (a pending update alone is not unhealthy; `last_sync` shows the latest automatic attempt, where `unavailable` means unreadable and resets on restart); if `status` shows a `next` command such as `w8ro platform repair opencode`, run it to repair the managed entry and synchronize the saved model list. Then open OpenCode, select a model from `w8ro.com`, and send a short prompt.

## Remove

```sh
w8ro platform remove opencode
```

This deletes `providers["w8ro.com"]` and its local key while keeping the rest of your global config.
