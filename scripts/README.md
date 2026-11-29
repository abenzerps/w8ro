# Scripts and Maintainer Tools

Nothing under `scripts/` is compiled into the `w8ro` binary (`cmd/w8ro`). This directory contains the repository documentation and release-contract test suite (run by `go test ./...`) alongside maintainer tools kept in the repository for auditability.

You do not need to run any maintainer tool to build or test from source:

- Standard test suite: `go test ./...`
- macOS kernel-enforced real-`HOME` isolation suite (`-tags heavy`): `./scripts/check-test-home-guard`

## Inventory

| Path | Audience | Purpose |
|---|---|---|
| `scripts/*_test.go` | Tests (`go test ./...`) | Verifies repository Markdown links and anchors, `docs/user/` structure and CLI reference coverage, `docs/releases/` formatting, and `build-artifact` version injection. |
| `scripts/check-test-home-guard` | Developer (macOS) | Runs the `-tags heavy` Seatbelt kernel-isolation suite (`W8RO_TEST_HOME_KERNEL=1`) to confirm tests cannot access the real `HOME` directory. |
| `scripts/build-artifact` | Maintainer | Builds deterministic `CGO_ENABLED=0` binaries with pinned version, source commit, `SOURCE_DATE_EPOCH`, and optional `-overlay` binding. |
| `scripts/check-release-audit` | Maintainer | Runs `go mod verify`, verifies the production third-party license and SHA-256 inventory across `darwin/arm64` and `linux/amd64`, and runs pinned `govulncheck` against `https://vuln.go.dev` (without downloading Go modules under `GOPROXY=off`). |
| `scripts/measure-release-baseline` | Maintainer | Wrapper around `./scripts/releasebaseline` for binary size, segment, and repeated startup baseline measurements. |
| `scripts/clientpresentation/` | Maintainer | Signs and verifies v3 compatibility manifests offline with Ed25519 keys. |
| `scripts/internal/releasetrust/` | Internal | Shared manifest and trust-verification helpers used by `clientpresentation` and `productrelease`. |
| `scripts/localrehearsal/` | Maintainer / Tests (`channeltest`) | Runs a sentinel-signed local HTTPS loopback release channel (`init`, `publish`, `serve`, `validate`, `clean`) for end-to-end updater rehearsals. |
| `scripts/platformschemas/` | Maintainer | Offline extractor and byte-exact verifier for Hermes Agent and OpenClaw tool-schema test archives (see [platformschemas/README.md](platformschemas/README.md)). |
| `scripts/productrelease/` | Maintainer | Builds official release artifacts, signs Ed25519 channel manifests (`stable.json`, `rc.json`), renders `install.sh`, and enforces rehearsal-marker guards. |
| `scripts/releasebaseline/` | Maintainer | Measures binary size, Mach-O/ELF details, and repeated startup latency baselines. |

Official release and compatibility signing keys are never stored in this repository; `productrelease` and `clientpresentation` are used offline in a maintainer environment.
