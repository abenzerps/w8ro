---
title: Install
description: Install and verify w8ro in your user session on macOS or Ubuntu.
---

Install w8ro in your own user account without administrator privileges.

## Requirements

- macOS 13 or later on Apple silicon.
- Ubuntu 24.04 LTS or later on x86_64. Other Linux distributions are not tested.
- On Linux, `curl` at `/usr/bin/curl` and a running systemd user manager. Sign in directly instead of `su` or `sudo -u`; without it, installation stops with `systemd_user_unavailable` before modifying permanent files (the script cleans up its temporary download directory).
- Default system utilities and a home directory owned by you that others cannot write to.

Run as your own user, not root. Windows is not supported yet, and Intel-based Macs are not supported.

## Install

```sh
curl -fsSL https://w8ro.com/install.sh | sh
```

The script downloads the release binary, checks its byte size and SHA-256, runs [`w8ro install`](cli.md#install) to write `~/.local/bin/w8ro`, updates your shell PATH when safe, and starts the user-session background service. In an interactive foreground terminal, a successful install opens the [terminal interface](terminal-interface.md).

See [Shell PATH entries](files.md#shell-path-entries), [Service](service.md), and [Fix installer errors](troubleshooting.md#fix-installer-errors) (or [Use a proxy](troubleshooting.md#use-a-proxy)).

## Check the installation

Open a new terminal and run:

```sh
w8ro version
```

This prints the installed version. If `w8ro` is not found, run `~/.local/bin/w8ro version` and follow the installer's PATH instructions.

## Verify before running

1. Download the script without running it and read its `version=` line:

```sh
curl -fsSL https://w8ro.com/install.sh -o install.sh
```

2. From that version on [GitHub Releases](https://github.com/abenzerps/w8ro/releases), download `installer-inventory.json` and `SHA256SUMS`.
3. Hash `install.sh` (`shasum -a 256 install.sh` on macOS; `sha256sum install.sh` on Linux) and match the `install.sh` entry in `installer-inventory.json`.
4. Confirm your platform's `hash=` in `install.sh` matches `w8ro-darwin-arm64` or `w8ro-linux-amd64` in `SHA256SUMS`.
5. Review `install.sh`, then run `sh ./install.sh`.

`install.sh` verifies the downloaded binary's byte size and SHA-256 against those values before running [`w8ro install`](cli.md#install). For macOS signing details, see [Known limits](compatibility.md#known-limits).

Next: [Quick start](quick-start.md).
