---
title: Service
description: Manage the background service, login startup, and foreground mode.
---

Inspect gateway health and manage the user-session service with [`w8ro service`](cli.md#service) and [`w8ro gateway`](cli.md#gateway), or `Service` and `System` → `Gateway Status` ([Terminal interface](terminal-interface.md)).

## Check service status

```sh
w8ro gateway status
w8ro gateway status --json
```

This probes the gateway directly (`starting`, `ready`, `degraded`, or `stopping`).

To check OS service registration and process state:

```sh
w8ro service status
```

## Manage the background service

The service runs under your user account (never root) via a macOS LaunchAgent or Linux `systemd` user service ([Installation and service](files.md#installation-and-service)):

- `w8ro service install`: install the service definition.
- `w8ro service start`: start the service.
- `w8ro service stop`: stop the service (up to five seconds for active requests).
- `w8ro service restart`: restart with the same shutdown window.
- `w8ro service uninstall`: remove the service while keeping accounts, keys, and tool connections.

## Keep the service running on login

On macOS, the LaunchAgent starts at login and restarts automatically (`KeepAlive`). On Linux, `systemd` restarts after failures, and installation tries to enable `linger` across logouts and reboots.

If `linger` is disabled on Linux, the service stops on logout; [`w8ro doctor`](cli.md#doctor) warns and prints `loginctl enable-linger "$USER"` ([Troubleshooting](troubleshooting.md)).

## Run in the foreground

```sh
w8ro gateway serve
```

Foreground mode stops on `Ctrl+C` or `SIGTERM` and inherits shell variables such as proxies. If the port is already in use, check `w8ro gateway status` and `w8ro service status`, then run `w8ro service stop` first.
