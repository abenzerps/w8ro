---
title: Quick start
description: Add an account, connect a tool, and make your first API request.
---

Sign in to an account, connect a tool or create an API key, and send your first request.

## 1. Install

Follow [Install](install.md) (or [Verify before running](install.md#verify-before-running)).

Open a new terminal and confirm `w8ro version`. Run `w8ro` if the [terminal interface](terminal-interface.md) did not open automatically; see [Service](service.md) if the service is stopped.

## 2. Add an account

1. Open `Add Account` and select `Google Gemini`.
2. Review the risk notice and steps, then select `Continue`.
3. Open the authorization link in your browser, then submit the authorization code or callback URL.

For CLI steps, see [Accounts](accounts.md).

## 3. Connect a tool or create an API key

Open `Platforms` or follow a tool guide: [Hermes Agent](tools/hermes-agent.md), [OpenClaw](tools/openclaw.md), or [OpenCode](tools/opencode.md).

For the `curl` example below or another client, create a general key in `API Keys` (or run `w8ro api-key create --name quick-start`). Save the full key before leaving; it is shown only once ([API keys](api-keys.md)).

## 4. Check that it works

In your tool, select a model from `w8ro.com` and send a short message.

For other clients, send a chat request with your general key and a `host_model_id` from `w8ro models list --json`:

```sh
curl -sS http://127.0.0.1:8765/v1/chat/completions \
  -H 'Authorization: Bearer <api-key>' \
  -H 'Content-Type: application/json' \
  -d '{"model":"<model-id>","messages":[{"role":"user","content":"Hello"}]}'
```

The reply is in `choices[0].message.content`. If no models are listed, run `w8ro models refresh`. See [Local API](api.md) for options and errors.
