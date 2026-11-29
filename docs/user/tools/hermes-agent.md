---
title: Hermes Agent
description: Connect and manage Hermes Agent with the local w8ro gateway.
---

Connect Hermes Agent via `Platforms` ([Terminal interface](../terminal-interface.md)) or [`w8ro platform`](../cli.md#platform).

## Requirements

- Initialize Hermes Agent first.
- Keep `~/.hermes` as a real directory owned by you (`0700`); w8ro never creates it or changes its permissions.

## Connect

```sh
w8ro platform setup hermes
```

This writes `providers["w8ro.com"]` in `~/.hermes/config.yaml` and/or `config.json` with the local endpoint, platform key, and `chat_completions` transport—and, when a fresh saved model catalog is available, `models` (with `supports_vision` for each model)—preserving comments and all unrelated bytes. Provider credentials are never written there; existing model choices and `SOUL` stay untouched, and the gateway refreshes the model list hourly when healthy.

## Check

```sh
w8ro platform status hermes
w8ro platform status hermes --json
```

This checks health and model-list status offline without changing files. Then open Hermes Agent, select a model from `w8ro.com`, and send a short prompt.

### Model-list sync and repair

The gateway refreshes the managed model list hourly when healthy. A pending update alone is not unhealthy; `last_sync` shows the latest automatic attempt (`unavailable` means unreadable, and resets on restart).

If `status` shows a `next` command such as `w8ro platform repair hermes`, run it to repair the managed entry and synchronize the saved model list.

## Remove

```sh
w8ro platform remove hermes
```

This deletes the `w8ro.com` entry and its local key while keeping `SOUL` and unrelated settings.
