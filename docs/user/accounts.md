---
title: Accounts
description: Add, list, reauthenticate, enable, disable, and delete accounts.
---

Manage accounts with [`w8ro account`](cli.md#account) or `Add Account` and `Manage Accounts` ([Terminal interface](terminal-interface.md)).

## Add an account

w8ro supports Google Gemini Personal accounts (Business, Workspace, and Vertex are not supported):

```sh
w8ro account add google-gemini --kind personal
```

1. Review the risk notice (`"Using w8ro may violate your provider's terms and put your account at risk of suspension."`) and steps, then confirm `Continue? [Y/n]`.
2. Open the authorization link in your browser.
3. Return and submit the authorization code or callback URL.

After saving, w8ro checks the account's model catalog; if models are not ready yet, it prints `w8ro models refresh --account <account-id>`.

## List accounts

```sh
w8ro account list
w8ro account list --json
```

This reads local state offline and prints each `<account-id>` used below.

## Sign in again

```sh
w8ro account reauth <account-id>
```

Reauthentication refreshes credentials only if the signed-in identity and account kind match the existing record.

## Enable or disable an account

```sh
w8ro account disable <account-id>
w8ro account enable <account-id>
```

Disabling excludes the account from serving models and quota views while keeping its saved credential.

## Prefer an account

```sh
w8ro account prefer <account-id>
```

This prioritizes `<account-id>` in the running gateway without bypassing locks or disabled states ([Prefer an account](routing.md#prefer-an-account)).

## Delete an account

```sh
w8ro account delete <account-id>
```

This deletes the local record and credential only; to revoke Google access, see [Revoke Google access](compatibility.md#revoke-google-access).
