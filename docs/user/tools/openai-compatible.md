---
title: OpenAI-compatible tools
description: Connect other OpenAI-compatible tools with a key and local URL.
---

Connect other OpenAI-compatible clients with a general API key and local URL. Compatibility outside [Hermes Agent](hermes-agent.md), [OpenClaw](openclaw.md), and [OpenCode](opencode.md) is not guaranteed.

## Requirements

- Running gateway ([Service](../service.md)) and at least one ready account with serving models ([Models](../models.md)).

## Connect

Create a general key in `API Keys` or via CLI ([API keys](../api-keys.md)):

```sh
w8ro api-key create --name my-tool
```

Save the full key and configure your tool's OpenAI-compatible provider:

| Setting | Value |
|---|---|
| Base URL | `http://127.0.0.1:8765/v1` |
| API key | `<your-api-key>` |
| Model | `<model-id>` from [`w8ro models list --json`](../cli.md#models-list) |

w8ro does not edit your tool's config files.

## Check

Send a short message from your tool, or a test request as in [4. Check that it works](../quick-start.md#4-check-that-it-works).

## Remove

Remove the provider settings from your tool and run `w8ro api-key delete <key-id>` ([API keys](../api-keys.md)).
