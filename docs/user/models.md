---
title: Models
description: List serving models, find tool model IDs, and refresh snapshots.
---

Inspect serving models and refresh saved model lists with [`w8ro models`](cli.md#models) or `Models` ([Terminal interface](terminal-interface.md)).

## List models

```sh
w8ro models list
w8ro models list --json
```

This reads saved snapshots offline, showing IDs, capabilities, freshness, and token limits. Disabled or unready accounts do not contribute models.

## Choose a model in a tool

Use `host_model_id` from `w8ro models list --json` in tool configs and API requests. The terminal interface shows it as `Model ID for tools`, and `GET /v1/models` returns the same `id` values ([Local API](api.md)).

w8ro never substitutes another model when a requested ID is unavailable.

## Refresh models

```sh
w8ro models refresh
w8ro models refresh --account <account-id>
```

Get `<account-id>` from [`w8ro account list`](cli.md#account-list) ([Accounts](accounts.md#list-accounts)). A successful refresh replaces that account's saved model list (including an empty list). On failure, the last valid snapshot stays usable and is marked stale; w8ro never invents default models.
