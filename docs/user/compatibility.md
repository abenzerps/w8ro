---
title: Compatibility
description: Review compatibility limits, Google access, and privacy links.
---

w8ro is an independent project, not affiliated with or endorsed by any provider or tool it connects to.
Using w8ro may violate your provider's terms and put your account at risk of suspension.

w8ro connects Google Gemini Personal accounts via an unofficial compatibility integration.

## Review Google access and scopes

Upstream changes, policy updates, or client revocation can stop sign-in, token renewal, or API requests at any time. Consider using a dedicated Google account.

Sign-in requests these OAuth scopes:

- `openid`, `userinfo.email`, `userinfo.profile` (sign-in, email, basic profile)
- `cloud-platform` (broad Google Cloud access)
- `cclog`, `experimentsandconfigs` (compatibility logging and configuration)

Tokens are used only for supported sign-in, model, quota, and chat requests.

## Revoke Google access

Deleting a local account or uninstalling w8ro does not revoke Google access ([Delete an account](accounts.md#delete-an-account)).

Open [Google Account third-party connections](https://myaccount.google.com/connections) and remove the app shown during sign-in.

## Understand external requests

When ready, the gateway checks hourly for a signed compatibility update and falls back to its built-in baseline; ongoing compatibility is not guaranteed.

See [https://w8ro.com/privacy/](https://w8ro.com/privacy/) for all automatic external requests and telemetry policy. Releases install only when you run [`w8ro update`](cli.md#update).

## Known limits

- Provider credentials and refresh tokens are plaintext in `~/.w8ro/state.json` ([Files and data](files.md#saved-data)).
- macOS release binaries are ad-hoc signed without Developer ID signing or notarization, so macOS may warn ([Verify before running](install.md#verify-before-running)).
- Embedded compatibility authorization values can be inspected or extracted from release binaries.
- Deleting a local account or uninstalling does not revoke provider access ([Revoke Google access](#revoke-google-access)).
