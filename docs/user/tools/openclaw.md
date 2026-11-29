---
title: OpenClaw
description: Connect and manage OpenClaw with the local w8ro gateway.
---

Connect OpenClaw via `Platforms` ([Terminal interface](../terminal-interface.md)) or [`w8ro platform`](../cli.md#platform).

## Requirements

- A saved model list from a ready account ([Models](../models.md)).
- `openclaw` on `PATH` for setup and repair so w8ro can run OpenClaw's config validator.

## Connect

```sh
w8ro platform setup openclaw
```

This writes `models.providers["w8ro.com"]` in your OpenClaw config ([Tool configuration](../files.md#tool-configuration)) with the local endpoint, platform key, and serving model list, preserving all other bytes and comments. Validation uses a private temporary workspace in `~/.w8ro`; prompt, workspace, and identity files are untouched.

## Check

```sh
w8ro platform status openclaw
w8ro platform status openclaw --json
```

This checks health and model-list status offline. Then open OpenClaw, select a model from `w8ro.com`, and send a short prompt.

### Model-list sync and repair

The gateway refreshes the managed model list hourly when healthy. A pending update alone is not unhealthy; `last_sync` shows the latest automatic attempt (`unavailable` means unreadable, and resets on restart).

If `status` shows a `next` command such as `w8ro platform repair openclaw`, run it in a working OpenClaw terminal to record a validated runtime for future background syncs. If setup or repair stops with `openclaw_validation_unavailable` or a validation failure, verify that a current `openclaw` release is active on `PATH` and that your existing config passes `openclaw config validate`.

## Remove

```sh
w8ro platform remove openclaw
```

This deletes `models.providers["w8ro.com"]` and its local key without needing the validator, keeping unrelated settings intact.
