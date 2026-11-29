---
title: Routing
description: Understand automatic selection, account preference, and failover.
---

Control account selection with automatic routing or [`w8ro account prefer`](cli.md#account-prefer) (`Manage Accounts` → `Prefer` in the [terminal interface](terminal-interface.md)).

## Route requests automatically

An eligible account must be enabled, signed in, ready, and list the exact requested model in its saved catalog.

Normally, w8ro skips accounts temporarily locked for that model. When no unlocked account is available, it may retry one timed-locked account at most once per hour per account and model.

The gateway tracks the active account separately per provider and model; a completed request updates only that model.

## Handle pre-response failover

Before a response starts, eligible failures retry on another ready account offering the same provider and exact model ID. Rate-limit locks apply per account and model, while provider account-restriction or verification rejections temporarily exclude that account in memory for 15 minutes; w8ro never substitutes models or crosses providers.

The first valid upstream content, tool-call, usage, or finish event closes failover; after that event, w8ro never switches accounts for streaming or non-streaming requests.

## Prefer an account

Pass an `<account-id>` from [`w8ro account list`](cli.md#account-list) ([Accounts](accounts.md#list-accounts)):

```sh
w8ro account prefer <account-id>
```

This requires a running gateway. It clears active selections for that provider and prioritizes `<account-id>` without bypassing locks or disabling failover; disabled or unready accounts cannot be preferred.

### Runtime state and quota

Selections, preferences, rate-limit locks, and temporary account exclusions live only in gateway memory and clear on restart. Saved [Quota](quota.md) values are informational and never control routing.
