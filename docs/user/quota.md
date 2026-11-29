---
title: Quota
description: View saved account quota and refresh quota snapshots.
---

Inspect and refresh saved quota with [`w8ro quota`](cli.md#quota) or `Quota Status` ([Terminal interface](terminal-interface.md)).

## Show saved quota

```sh
w8ro quota show
w8ro quota show --json
```

This reads saved local data offline; disabled accounts and accounts needing sign-in are omitted.

## Read quota values

In `Quota Status`, rows are grouped by account, pool, and window. Percentages round down (`<1%` when positive below one percent), missing values show `—`, and timers show remaining time (`due` once elapsed).

In CLI text and `--json` output, each row is one account and provider bucket (not one-to-one with model families):

- `remaining_micros`: remaining allowance out of `1000000` (`0` exhausted, `1000000` full).
- `reset_at`: UTC timestamp when reported.

## Refresh quota

```sh
w8ro quota refresh
```

This queries eligible accounts and reports partial success if some fail, keeping failed accounts' last valid snapshots marked stale. Saved quota is display-only and never controls [Routing](routing.md).
