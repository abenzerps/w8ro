# w8ro Architecture

## What w8ro is

w8ro is a local, single-user HTTP gateway, CLI, and terminal interface (TUI) that connects local coding tools to supported provider accounts over an authenticated OpenAI-compatible API on loopback. It runs inside the user's own operating-system session and keeps all binaries, service definitions, and saved data inside the user's home directory. w8ro is not a cloud service, is not a multi-user server, and collects no telemetry or analytics; outbound network traffic goes only to configured provider endpoints, the signed release channel, and the signed compatibility manifest.

## Overview

```text
  Local Tools (Hermes Agent, OpenClaw, OpenCode, OpenAI-compatible clients)
        │  HTTP + Bearer key (exact Host check)
        ▼
  ┌──────────────────────────────────────────────────────────────────────┐
  │  w8ro gateway  (127.0.0.1:8765, optional [::1]:8765)                 │
  │  Supervised by launchd (macOS) or systemd --user (Linux)             │
  │                                                                      │
  │  /v1/models, /v1/chat/completions ──▶ Router ──▶ Provider Adapter    │
  │  /healthz (no auth, secret-free)      (in-mem)   (Google Gemini)     │
  │  /internal/v1/* (management key)                                     │
  └───────▲──────────────────┬─────────────────────────┬─────────────────┘
          │                  │                         │
  CLI / TUI (w8ro) ──────────┴──▶ ~/.w8ro/ (0700)      ├──▶ Provider OAuth & SSE APIs
  (same binary)                   state, catalog,      ├──▶ compat.w8ro.com (Ed25519)
          │                       quota, caches        │
          └────────────────────────────────────────────┴──▶ dl.w8ro.com (Ed25519)
                                                            (w8ro update & daily notice)
```

A single `w8ro` executable provides the CLI, interactive TUI, local HTTP gateway, user-service installer, and self-updater. Background service units launch `w8ro gateway serve --managed` under the current user account, and the running gateway coordinates hourly compatibility, stale catalog/quota, and tool model-list refreshes alongside daily update-notice checks.

## Code map

| Package | Responsibility |
|---|---|
| `cmd/w8ro` | Composition root wiring CLI commands, TUI, gateway server, background loops, repositories, and registries. |
| `cmd/w8binder` | Offline release-time binder that injects a non-public compatibility profile through a Go compiler `-overlay`. |
| `internal/core/accounts` | Pure domain identities, account states, and validation rules. |
| `internal/core/models` | Host, provider, and upstream execution model identities, capabilities, and token limits. |
| `internal/core/catalog` | Provider-agnostic catalog snapshots and host-model merge logic. |
| `internal/core/router` | In-memory account-by-model candidate selection, preferences, rate-limit locks, and entitlement exclusions. |
| `internal/app` | Application use cases, stable error contracts, and interfaces for state, catalog, quota, providers, and platforms. |
| `internal/gateway` | Loopback HTTP server, `Host` validation, constant-time bearer auth, `/v1` OpenAI routes, `/healthz`, and `/internal/v1` control routes. |
| `internal/providers` | Explicit compile-time provider catalog and bound-profile contract. |
| `internal/providers/googlegemini` | Google Gemini Personal OAuth, refresh, catalog, quota, SSE execution, and compatibility-manifest adapter. |
| `internal/providers/googlegemini/clientpresentationtrust` | Compile-time pinned Ed25519 public key, signing domain, URL, and shared v3 schema and verification logic for the compatibility manifest. |
| `internal/platforms` | Explicit compile-time tool catalog and shared static model-list projection. |
| `internal/platforms/hermes` | Hermes Agent YAML/JSON span-splicing connection and model-sync adapter. |
| `internal/platforms/openclaw` | OpenClaw JSON5 span-splicing adapter, CLI candidate validator, and runtime-binding store. |
| `internal/platforms/opencode` | OpenCode global JSONC/JSON span-splicing connection and model-sync adapter. |
| `internal/state` | Strict JSON state codec and revision/generation compare-and-swap repository for `state.json`. |
| `internal/catalog` | Bounded JSON codecs and repository for `catalog.json` and `catalog-provenance.json`. |
| `internal/quota` | Bounded JSON codec and repository for informational `quota.json` snapshots. |
| `internal/localfs` | Path-safety verification, `0700`/`0600` checks, cross-process `flock`, lifecycle staging, and atomic replacement. |
| `internal/fsperm` | Platform permission admission rules, including Linux private-group checks. |
| `internal/posixacl` | Linux-only POSIX ACL reader used to enforce private access rules. |
| `internal/localfs/aclprobe` | macOS-only ACL inspection helper used by `internal/localfs`. |
| `internal/runtime` | macOS `launchd` LaunchAgent and Linux `systemd --user` service adapters. |
| `internal/lifecycle` | Transactional binary install, replacement, rollback, shell PATH handling, and uninstall flows. |
| `internal/productchannel` | Pure Ed25519 release-channel verification, pinned keys, expiration checks, and monotonic floor rules. |
| `internal/update` | Release-channel client, size/SHA-256 download staging, self-update, rollback, and daily notice state. |
| `internal/tui` | Thin Bubble Tea v2 / Lip Gloss v2 terminal interface consuming `internal/app` ports. |
| `internal/config` | Canonical `~/.w8ro` filenames, owned `w8ro.com` endpoint name, and loopback gateway defaults. |
| `internal/semver` | Release semantic-version parsing and ordering rules. |
| `internal/version` | Build-time version and source revision identity (`v0.0.0-dev` by default). |
| `internal/taskboundary` | Filesystem boundary checks used by `cmd/w8binder`. |
| `internal/testhome`, `internal/providers/imageconformance` | Test-only home-directory isolation and provider image-conformance helpers. |
| `scripts/` | Documentation and release-contract tests (`scripts`) and maintainer tools for reproducible builds, offline release and compatibility signing, vulnerability audits (`govulncheck` against `https://vuln.go.dev`), schema archiving, and loopback update rehearsal; see [scripts/README.md](scripts/README.md). |

Dependency direction flows strictly inward:

- `internal/core/*` imports only the Go standard library and sibling `internal/core/*` packages.
- `internal/app` imports only `internal/core/*` and `internal/version`, keeping application logic decoupled from HTTP, storage, providers, and tools.
- `internal/gateway` and `internal/tui` depend on `internal/app` interfaces and never import concrete providers, platforms, or repositories.
- Concrete provider and platform adapters implement `internal/app` ports without importing `internal/gateway` or each other; `cmd/w8ro` is the sole composition root.

## Request lifecycle

`GET /v1/models` returns the merged, read-only serving host model list from validated local state and catalog snapshots, attaching `W8-Model-Catalog-Refresh-Required` or `W8-Model-Catalog-Identity-Conflict` headers when applicable.

`POST /v1/chat/completions` runs through six stages:

1. **Admission and bearer auth:** `internal/gateway` enforces the exact loopback `Host` header, connection cap, and shutdown admission state, then verifies `Authorization: Bearer <key>` in constant time across fixed platform-key and SHA-256 generic-key slots.
2. **Decode and field validation:** The handler enforces a 50 MiB body limit and strict JSON decoding (rejecting duplicate keys and invalid Unicode), classifying fields against a locked request matrix supporting text, `image_url` (base64 data URLs or HTTP(S) URLs on user and tool messages), function tools, tool calls/results, and streaming options (`stream`, `stream_options.include_usage`).
3. **Host model resolution:** A read-only `HostModelResolver` maps the requested host model ID to a provider offering and contributing accounts using validated local state and catalog data without calling upstream.
4. **Account-by-model selection:** `internal/core/router` filters enabled, signed-in, ready accounts offering the exact provider and model ID (and `image_input` capability when images are present), excludes locked or unentitled account-model pairs, and orders candidates by tool-continuation hint, active per-model account, preferred provider account, and deterministic creation/ID order (allowing at most one hourly probe when all matching accounts are timed-locked).
5. **Execution and stream translation:** `internal/app.ChatExecutionUseCase` invokes the provider `Executor`, which borrows an OAuth access token synchronously, posts to the upstream SSE endpoint, and emits normalized `content`, `tool_call`, `usage`, and `finish` events. `internal/gateway` translates those events into either a buffered JSON completion (capped at 16 MiB) or flushed OpenAI SSE chunks ending in `[DONE]` (or a terminal `event: error` on mid-stream failure).
6. **Failover boundary:** Before any valid upstream event arrives, eligible pre-response failures (rate limits, auth rejections, unentitled models, pre-execution refusals) lock or exclude that account-model pair—while provider account-restriction or verification rejections (`account_restricted`) exclude the account in memory for 15 minutes—and may fail over to another ready account for the same provider and exact model ID. Once the first valid upstream `content`, `tool_call`, `usage`, or `finish` event is observed, no account or provider failover occurs for either streaming or non-streaming requests.

## Local trust boundary

The gateway listens only on `127.0.0.1:8765` and, when IPv6 loopback is available, `[::1]:8765`. Listeners share a cap of 256 concurrent connections with a 10-second header-read timeout, a 60-second idle timeout, and no write timeout so streaming responses are not cut off. Every route rejects absolute request URIs and any `Host` header other than `127.0.0.1:8765`, `localhost:8765`, or `[::1]:8765` with HTTP `403` (`permission_denied`).

Local bearer credentials are separated by purpose:

| Key type | Storage in `state.json` | Accepted routes | Purpose |
|---|---|---|---|
| Platform key | Per-tool gateway key | `/v1/models`, `/v1/chat/completions`, `/v1`, and `/v1/*` | Managed credential written to connected tool configs. |
| General API key | SHA-256 verifier only | `/v1/models`, `/v1/chat/completions`, `/v1`, and `/v1/*` | User-created key for custom tools and scripts; shown once at creation. |
| Local management key | Single local key | `/internal/v1/*` only | CLI and TUI control (account preference, observations, sync status); rejected on `/v1` and `/v1/*`. |

`GET /healthz` requires no bearer token and returns secret-free JSON (`status`, `serving`, compatibility state and revision floor, version, and revision). Gateway responses and structured logs emit only closed error codes and allowlisted metadata, never raw upstream bodies, tokens, or `state.json` bytes.

Durable data lives under `~/.w8ro` (`0700` directory, `0600` files) and is accessed exclusively through `internal/localfs` with `O_NOFOLLOW`, owner, mode, parent, and ACL checks, a cross-process `mutation.lock` lease, and `fsync` plus atomic rename. Provider credentials and refresh tokens in `state.json` are stored as plaintext JSON; POSIX permissions do not protect them against processes running under the same user account, system administrators, offline disk copies, or shared backups. See [docs/user/files.md](docs/user/files.md), [docs/user/api.md](docs/user/api.md), [docs/user/api-keys.md](docs/user/api-keys.md), and [SECURITY.md](SECURITY.md).

## Tool integration

Managed tool adapters implement an `Inspect` → `Plan` → `Apply` workflow scoped to a single owned `w8ro.com` entry carrying the local gateway URL, a managed platform key, and tool-specific connection and model metadata—never provider account credentials. Each adapter parses native syntax into exact byte spans and splices only the `w8ro.com` entry with atomic replacement, preserving comments, key order, indentation, and unrelated sections verbatim. Running `w8ro platform repair <tool>` executes connected reconciliation to restore drifted entries, `0600` file permissions, mismatched keys, stale model lists, or OpenClaw's saved runtime registration.

- **Hermes Agent** ([guide](docs/user/tools/hermes-agent.md)): splices `providers["w8ro.com"]` in `~/.hermes/config.yaml` and/or `~/.hermes/config.json` and synchronizes its model list while never creating `~/.hermes` or modifying unrelated keys.
- **OpenClaw** ([guide](docs/user/tools/openclaw.md)): splices `models.providers["w8ro.com"]` in the resolved JSON5 config (`OPENCLAW_CONFIG_PATH`, `OPENCLAW_STATE_DIR`, or `~/.openclaw/openclaw.json`), validates candidates via OpenClaw's CLI validator in a private workspace under `~/.w8ro`, and stores validated runtime paths in `~/.w8ro/openclaw-runtime.json` for hourly model-list sync.
- **OpenCode** ([guide](docs/user/tools/opencode.md)): splices `providers["w8ro.com"]` in the global JSONC/JSON config (`OPENCODE_CONFIG_DIR` or `${XDG_CONFIG_HOME:-~/.config}/opencode`) without invoking OpenCode and keeps its model list updated during the gateway's hourly refresh cycle.

Other OpenAI-compatible clients connect directly with a general API key without w8ro modifying their configuration files ([guide](docs/user/tools/openai-compatible.md)).

## Distribution and trust

Binary delivery and runtime compatibility updates rely on separate verification mechanisms:

- **Installer script:** `install.sh` downloads the platform binary over HTTPS and verifies its exact byte size and SHA-256 digest before executing `w8ro install --from-bootstrap`; running the piped script relies on domain and TLS unless verified against GitHub Releases first ([install](docs/user/install.md#verify-before-running)).
- **Release channel and updater:** `w8ro update` fetches the fixed channel (`https://dl.w8ro.com/channel/v1/stable.json` or `rc.json`), verifies its Ed25519 signature against compile-time pinned public keys, enforces expiration and a persisted monotonic sequence and version floor, and checks the downloaded binary's exact byte size and SHA-256 digest before atomic replacement (retaining `~/.local/bin/.w8ro.previous` for `w8ro update --rollback`). The gateway's background check queries the channel at most once per day and displays notices without auto-installing ([update and uninstall](docs/user/update-and-uninstall.md)).
- **Compatibility manifest:** Provider client-presentation metadata (`https://compat.w8ro.com/google-gemini-client-presentation-v3.json`) uses a separate compile-time Ed25519 key, is cached in `~/.w8ro`, refreshes hourly (plus at most once per hour after provider rejection), and falls back to a compiled-in baseline whenever absent, invalid, or expired.
- **macOS signing:** Release binaries on macOS are ad-hoc signed (`codesign --force --sign -`), not Developer ID signed or Apple notarized.
- **Build-time profile binding:** Release builds embed a non-public compatibility profile via `cmd/w8binder` and a Go `-overlay` replacing `cmd/w8ro/provider_profiles_unbound.go`, so release binaries cannot be rebuilt bit-for-bit from public source alone; users verify downloaded artifacts through the published signatures and SHA-256 checksums ([install](docs/user/install.md)).

## Design decisions

1. **Single binary with `CGO_ENABLED=0`**
   - **Decision:** Compile CLI, TUI, gateway, installer, and updater into one Go executable with `CGO_ENABLED=0` and `GO_EXTLINK_ENABLED=0`.
   - **Rationale:** Simplifies distribution, atomic self-replacement, and cross-target builds without C toolchains.
   - **Trade-off:** OS and tool integration relies on pure-Go syscalls, external commands (`launchctl`, `systemctl`, and the OpenClaw CLI for validation), and—for macOS ACL inspection without cgo—Go dynamic imports into `libSystem` (`internal/localfs/aclprobe/bridge_darwin_arm64.go`).

2. **User session only, no root**
   - **Decision:** Refuse `UID 0` across mutating CLI commands, installation (`~/.local/bin/w8ro`), and user services (`LaunchAgent` and `systemd --user`).
   - **Rationale:** Contains filesystem access to one user account and avoids elevated privileges.
   - **Trade-off:** Linux hosts require an active user service manager (and `linger` for persistence after logout), and multi-user hosting is unsupported.

3. **Loopback-only HTTP with exact `Host` checks**
   - **Decision:** Bind only `127.0.0.1:8765` (and `[::1]:8765` if available) and reject non-loopback `Host` headers or absolute request URIs.
   - **Rationale:** Blocks LAN exposure and browser DNS-rebinding attacks against local bearer keys.
   - **Trade-off:** Remote machines and isolated containers without host-loopback access cannot reach the gateway directly.

4. **Explicit OpenAI-compatible subset**
   - **Decision:** Expose only `GET /v1/models` and `POST /v1/chat/completions` with a strict field classification matrix instead of proxying raw upstream APIs.
   - **Rationale:** Gives tools a predictable surface with sanitized, provider-independent errors.
   - **Trade-off:** Unsupported or non-canonical `/v1` and `/v1/*` endpoints return authenticated structured `404` (`unsupported_endpoint`, `Cache-Control: no-store`) without redirects or path reflection, and unsupported parameters (`response_format`, `logprobs`, `n > 1`) return structured rejection errors.

5. **No failover after the first valid upstream event**
   - **Decision:** Stop account and provider failover once upstream yields any valid `content`, `tool_call`, `usage`, or `finish` event, for both streaming and non-streaming calls.
   - **Rationale:** Prevents stitching partial answers from two accounts or duplicating tool calls mid-generation.
   - **Trade-off:** Mid-stream upstream errors terminate the request instead of retrying on another account.

6. **Plaintext local state with POSIX permissions**
   - **Decision:** Store provider tokens as plaintext JSON in `~/.w8ro/state.json` guarded by `0700`/`0600` modes, ownership, symlink, and ACL checks instead of an OS keychain or passphrase prompt.
   - **Rationale:** Lets the unattended background service refresh credentials without interactive unlock prompts or platform keychain daemons.
   - **Trade-off:** Same-user malware, administrators, and unencrypted backups can read saved credentials.

7. **Comment-preserving span edits for tool configs**
   - **Decision:** Parse YAML, JSON5, and JSONC into byte spans and splice only the `w8ro.com` entry rather than re-serializing whole config files.
   - **Rationale:** Keeps user comments, formatting, key ordering, and unknown fields intact.
   - **Trade-off:** Adapters maintain custom bounded parsers and fail closed on unsupported syntax rather than rewriting files.

8. **Compile-time provider and platform registration**
   - **Decision:** Register providers (`internal/providers`) and platforms (`internal/platforms`) explicitly in catalog functions with no `init()` registration, reflection discovery, or runtime plugins.
   - **Rationale:** Keeps startup deterministic, reviewable, and free of dynamic code loading.
   - **Trade-off:** Adding a provider or tool integration requires a source change and rebuild.

9. **Separately signed release and compatibility channels**
   - **Decision:** Sign binary releases and provider compatibility manifests with independent compile-time Ed25519 keys, expiration bounds, and a compiled-in compatibility baseline.
   - **Rationale:** Allows compatibility metadata updates without shipping a full binary while isolating binary-replacement trust.
   - **Trade-off:** Key rotation requires a new release, and hosts that cannot reach the manifest keep the last valid non-expired cached manifest or fall back to the compiled-in baseline.

## Testing

The test suite is organized into distinct layers:

- **Unit, contract, and fuzz tests:** Deterministic tests across packages using injectable clocks, filesystems, and HTTP transports, alongside Go fuzz targets for parsers, state codecs, and request/auth paths.
- **Conformance and documentation suites:** Shared platform conformance tests (`internal/platforms`), provider image conformance helpers (`internal/providers/imageconformance`), and Markdown link and user-doc checks (`scripts/`).
- **Build-tagged suites:** Lifecycle, binder, PTY, and release-packaging tests live behind `heavy`; platform-specific probe suites use `evidence`; installer/updater bootstrap test harnesses use `bootstraptest`; external tool E2E and channel-rehearsal harnesses (`hermes_e2e`, `openclaw_e2e`, `opencode_e2e`, `channeltest`) run only when their build tags are set.
- **Home isolation:** `internal/testhome` runs tests inside temporary `0700` home directories, reinforced on macOS by a Seatbelt kernel guard (`scripts/check-test-home-guard`) that denies access to the real home directory.

Repository checks use the pinned Go toolchain declared in `go.mod` for formatting (`gofmt`), static analysis (`go vet`, plus `golangci-lint` configured in `.golangci.yml`), and tests across the default suite (`go test ./...`) and the `heavy` and `evidence` build-tagged surfaces. Release candidates are verified on macOS (Apple silicon) and Ubuntu (x86_64) before release.

## Known limits

- **Operating systems:** Only macOS 13 or later on Apple silicon and Ubuntu 24.04 LTS or later on x86_64 are supported. Windows is not supported yet; Intel-based Macs and other architectures are not supported ([install](docs/user/install.md)).
- **Unsupported-platform ACL checks:** Source builds outside `darwin && arm64` and `linux` fail closed on descriptor ACL checks because ACL inspection is implemented only for those build targets.
- **Provider scope:** Only Google Gemini Personal accounts are implemented, via an unofficial compatibility integration that can break when upstream changes ([compatibility](docs/user/compatibility.md), [accounts](docs/user/accounts.md)).
- **Plaintext local credentials:** Provider credentials, platform keys, and the local management key are stored unencrypted in `~/.w8ro/state.json`, protected only by user ownership and POSIX permissions ([files](docs/user/files.md)).
- **No upstream revocation:** Deleting an account or running `w8ro uninstall --purge` removes local records without revoking third-party access on the provider side ([accounts](docs/user/accounts.md#delete-an-account), [update and uninstall](docs/user/update-and-uninstall.md)).
- **macOS signing:** Release binaries are ad-hoc signed without Developer ID signing or Apple notarization ([compatibility](docs/user/compatibility.md#known-limits), [install](docs/user/install.md#verify-before-running)).
- **API subset:** Only `GET /v1/models` and `POST /v1/chat/completions` (text, `image_url`, and function tools) are supported; audio input, `response_format`, and other OpenAI endpoints are not ([local API](docs/user/api.md)).
- **In-memory routing state:** Active-model selections, account preferences, rate-limit locks, and temporary account-restriction exclusions reset when the gateway restarts, and cached quota snapshots do not influence routing ([routing](docs/user/routing.md)).
- **Development builds:** Binaries built directly from public source report `v0.0.0-dev` and omit the bound compatibility profile, so installation, account sign-in/reauth, gateway serving, catalog/quota refresh, and update checks, upgrades, or rollbacks are disabled.
