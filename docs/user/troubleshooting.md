---
title: Troubleshooting
description: Fix common errors, run w8ro doctor, or configure a proxy.
---

Fix common first-run errors, inspect local health with [`w8ro doctor`](cli.md#doctor), or configure a proxy.

## Fix first-run errors

| Symptom | Fix |
|---|---|
| `w8ro: command not found` | Open a new terminal, or run `~/.local/bin/w8ro version` and check [Shell PATH entries](files.md#shell-path-entries). |
| Connection refused on `127.0.0.1:8765` | Check `w8ro gateway status` and `w8ro service status`; start the service ([Service](service.md)). |
| HTTP `401` (`gateway_unauthorized`) | Send `Authorization: Bearer <api-key>` with a valid key ([API keys](api-keys.md)). |
| Empty `data` from `GET /v1/models` | Run `w8ro models refresh`, then check `w8ro account list`. |

## Run diagnostics

```sh
w8ro doctor
w8ro doctor --json
```

Diagnostics are read-only and offline; output omits credentials, authorization links, and full paths. Also available in `System` → `Diagnostics` ([Terminal interface](terminal-interface.md)).

- `System`: checks OS/architecture (`[OK]` on macOS Apple silicon and Linux x86_64, `[WARN]` otherwise; distro/OS version is not checked) and warns on Linux if `linger` is disabled.
- `Local state`: checks `~/.w8ro` presence, schema, ownership, permissions, and temporary files.
- `Updates`: reads cached update status and background-check state ([Change background update checks](update-and-uninstall.md#change-background-update-checks)).

Checks report `[OK]`, `[INFO]`, `[WARN]`, or `[UNSAFE]`. Follow any action printed under a check; if update status is unknown, run [`w8ro update --check`](cli.md#update).

| Exit code | Meaning |
|---|---|
| `0` | Only `OK` and `INFO`. |
| `1` | At least one `WARN` (no `UNSAFE`), or output failed. |
| `2` | At least one `UNSAFE`, or invalid arguments. |

`--json` outputs `schema_version` `1` with top-level `ok`, `warning`, or `unsafe`.

## Fix installer errors

| Code | Cause | Fix |
|---|---|---|
| `unsupported_platform` | Unsupported OS/CPU, missing Linux `/usr/bin/curl`, or missing default utility. | Check [Requirements](install.md#requirements), install `curl` (`sudo apt install curl`), or restore utilities. |
| `root_refused` | Ran as `root`. | Run as your own non-root user. |
| `permission_denied` | `$HOME` is unset, not owned by you, or group/world writable. | Fix `$HOME` ownership and permissions. |
| `systemd_user_unavailable` | No Linux systemd user session (`su` / `sudo -u`). | Sign in directly as that user ([Requirements](install.md#requirements)). |
| `service_failed` | Service did not start. | Run [`w8ro service status`](cli.md#service-status) ([Service](service.md)). |

Required utilities: `/usr/bin/curl`, `/usr/bin/mktemp`, `/usr/bin/mkfifo`, `/usr/bin/head`, `/usr/bin/wc`, `/bin/ls`, `/bin/chmod`, `/bin/rm`, `/bin/rmdir`, plus `/usr/bin/shasum` (macOS) or `/usr/bin/sha256sum` (Linux).

## Use a proxy

- **`install.sh`**: reads `https_proxy` then `HTTPS_PROXY` (ignores `HTTP_PROXY`, `ALL_PROXY`, `NO_PROXY`); accepts unauthenticated `http://`/`https://` URLs and bypasses loopback.
- **`w8ro update` and compatibility checks**: read `HTTPS_PROXY`/`https_proxy` and `NO_PROXY`/`no_proxy` (ignore `HTTP_PROXY`, `ALL_PROXY`); accept unauthenticated `http://`/`https://` URLs without query/fragment and bypass loopback.
- **Gateway and sign-in**: use standard `HTTPS_PROXY`, `HTTP_PROXY`, `NO_PROXY` (and lowercase). Local CLI-to-gateway calls never use a proxy.

Background services do not load `.zshrc` or `.bashrc`. Set proxy variables in your user service manager or test with [`w8ro gateway serve`](cli.md#gateway-serve).

## Report a problem

Report bugs in [GitHub Issues](https://github.com/abenzerps/w8ro/issues) or via [https://w8ro.com/contact/](https://w8ro.com/contact/) and include `w8ro doctor` output. Do not share tokens, authorization links, raw provider responses, or files from `~/.w8ro`.
