---
title: CLI reference
description: Browse all w8ro CLI commands, actions, usage patterns, and flags.
---

Reference for public `w8ro` commands, actions, usage syntax, and flags.

## Commands

- [`w8ro install`](#install) — Install or repair the current binary and background service
- [`w8ro update`](#update) — Check for or install a verified product update
- [`w8ro uninstall`](#uninstall) — Remove w8ro and optionally delete accounts and settings
- [`w8ro setup`](#setup) — Set up accounts, platforms, and the service
- [`w8ro account`](#account) — Manage accounts
- [`w8ro api-key`](#api-key) — Manage API keys
- [`w8ro models`](#models) — Manage the model catalog
- [`w8ro quota`](#quota) — Inspect and refresh quota
- [`w8ro gateway`](#gateway) — Run and inspect the gateway
- [`w8ro platform`](#platform) — Manage platform connections
- [`w8ro service`](#service) — Manage the service
- [`w8ro doctor`](#doctor) — Check the system, local state and updates
- [`w8ro version`](#version) — Show version
- [`w8ro help`](#help) — Show help

## install

Install or repair the current binary and background service

```text
w8ro install [--no-launch]
```

Flags:

- `--no-launch` — Do not open the TUI after installation

## update

Check for or install a verified product update

```text
w8ro update [--check | --rollback | --background-check=<on|off>]
```

Flags:

- `--check` — Check for updates without changing any files
- `--rollback` — Restore the previous installed version
- `--background-check=<on|off>` — Enable or disable background update checks

## uninstall

Remove w8ro and optionally delete accounts and settings

```text
w8ro uninstall [--yes] [--keep-connections] [--purge]
```

Flags:

- `--yes` — Use default answers without prompting
- `--keep-connections` — Keep platform connections
- `--purge` — Also delete accounts and settings in ~/.w8ro

## setup

Set up accounts, platforms, and the service

```text
w8ro setup
```

## account

Manage accounts

```text
w8ro account <action> [arguments]
```

### account add

Add a Google Gemini personal account

```text
w8ro account add google-gemini --kind personal
```

Flags:

- `--kind personal` — Use a personal account

### account reauth

Reauthenticate an account

```text
w8ro account reauth <account-id>
```

### account enable

Enable an account

```text
w8ro account enable <account-id>
```

### account disable

Disable an account

```text
w8ro account disable <account-id>
```

### account delete

Delete a local account

```text
w8ro account delete <account-id>
```

### account prefer

Prefer an account for the running gateway

```text
w8ro account prefer <account-id>
```

### account list

List accounts

```text
w8ro account list [--json]
```

Flags:

- `--json` — Output JSON

## api-key

Manage API keys

```text
w8ro api-key <action> [arguments]
```

### api-key create

Create an API key

```text
w8ro api-key create --name <name> [--show-key]
```

Flags:

- `--name <name>` — Set the API key name
- `--show-key` — Allow key output to non-terminal stdout

### api-key list

List API keys

```text
w8ro api-key list [--json]
```

Flags:

- `--json` — Output JSON

### api-key delete

Delete an API key

```text
w8ro api-key delete <key-id>
```

## models

Manage the model catalog

```text
w8ro models <action> [arguments]
```

### models list

List catalog models

```text
w8ro models list [--json]
```

Flags:

- `--json` — Output JSON

### models refresh

Refresh the model catalog

```text
w8ro models refresh [--account <account-id>]
```

Flags:

- `--account <account-id>` — Refresh only this account

## quota

Inspect and refresh quota

```text
w8ro quota <action> [arguments]
```

### quota show

Show cached quota

```text
w8ro quota show [--json]
```

Flags:

- `--json` — Output JSON

### quota refresh

Refresh account quota

```text
w8ro quota refresh
```

## gateway

Run and inspect the gateway

```text
w8ro gateway <action> [arguments]
```

### gateway serve

Run the gateway in the foreground

```text
w8ro gateway serve
```

### gateway status

Show gateway status

```text
w8ro gateway status [--json]
```

Flags:

- `--json` — Output JSON

## platform

Manage platform connections

```text
w8ro platform <action> hermes|openclaw|opencode
```

### platform inspect

Inspect a platform connection

```text
w8ro platform inspect hermes|openclaw|opencode
```

### platform setup

Connect a platform

```text
w8ro platform setup hermes|openclaw|opencode
```

### platform status

Show platform connection status

```text
w8ro platform status hermes|openclaw|opencode [--json]
```

Flags:

- `--json` — Output JSON

### platform repair

Repair a platform connection

```text
w8ro platform repair hermes|openclaw|opencode
```

### platform remove

Disconnect a platform

```text
w8ro platform remove hermes|openclaw|opencode
```

## service

Manage the service

```text
w8ro service <action>
```

### service install

Install the managed service

```text
w8ro service install
```

### service start

Start the managed service

```text
w8ro service start
```

### service stop

Stop the managed service

```text
w8ro service stop
```

### service restart

Restart the managed service

```text
w8ro service restart
```

### service status

Show managed service status

```text
w8ro service status
```

### service uninstall

Uninstall the managed service

```text
w8ro service uninstall
```

## doctor

Check the system, local state and updates

```text
w8ro doctor [--json]
```

Flags:

- `--json` — Output JSON

## version

Show version

```text
w8ro version [--json]
```

Flags:

- `--json` — Output JSON

## help

Show help

```text
w8ro help [<command> [<action>]]
```
