# Platform schema archive maintenance

This offline maintainer command generates and verifies tool-schema archives
for supported platforms. It is not part of the installed product. Normal Go
tests and CI need neither platform installation nor Python/Node. No dependency
is downloaded.

## Inputs and outputs

From the repository root, with the pinned Go toolchain:

```sh
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go run ./scripts/platformschemas \
  --platform hermes --source /absolute/hermes-agent \
  --revision d923a5eb487a17c0a68801bba9ef0f56c81040a8 \
  --runtime /absolute/hermes-python --out /absolute/new-archive

GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go run ./scripts/platformschemas \
  --platform openclaw --source /absolute/openclaw-package \
  --revision 0790d9f593ad30c940ed93b5872a8cf6d6f3cf8c \
  --runtime /absolute/openclaw-node --out /absolute/new-archive \
  --previous /absolute/previous-archive
```

Source/runtime/output/previous paths must be explicit and absolute. Use physical
paths without symlink ancestors (for example `/private/tmp` on macOS).
`--out` must not exist, its parent must exist, and output cannot be inside the
source. Put a new revision in a new archive directory, even if its platform
version label is unchanged. `--previous` compares parameter schemas by tool name
and prints sorted added/removed/changed names; object-key order is ignored.
Neither source nor previous archive is written. No update or installation runs.

`--verify /absolute/archive` replaces `--out`: regenerate in memory and compare
all generated files byte-for-byte, including source hashes, runtime metadata and
helper fingerprint. A runtime change can require a new manifest even when the
schemas are identical. README prose and independent normalization goldens are
maintained separately and are never overwritten by the generator.

The Go custodian validates revision before starting the helper. Hermes requires
the full current Git HEAD and compares tracked public source bytes against that
revision; its source version label comes from the nearest release tag via
`git describe --tags --abbrev=0`. OpenClaw requires matching package/build-info
versions and a full or unambiguous recorded-commit prefix. Its distribution has
no Git checkout; `build-info.json` is the package's provenance claim, not an
independent signature. The manifest records exact consumed public source paths
relative to the supplied root and SHA-256 hashes, platform version/revision,
runtime executable name/version and helper SHA-256. `--verify` validates these
against the supplied source/runtime. It does not fetch or authenticate an
upstream release.

Go writes every archive with the same rule: fixed struct envelope field order
(`source_revision`, `schemas`; then `kind`, `name`, `source`, `parameters`),
two-space indentation, UTF-8, literal HTML characters and final LF. Free JSON
objects, including every `parameters` subtree, have sorted keys. Go decodes
helper output with `UseNumber`, preserving number spellings and precision.
Selection order is preserved for arrays. Helper-language serialization is not
the canonical writer.

## Runtime and isolation

Use the already installed platform's own interpreter directly, not its CLI
launcher: tested Hermes Python **3.14.7** and OpenClaw Node **26.5.0**. The
recorded runtime executable name and version are in each archive's manifest
(without host-specific paths or profile/state locations). The helpers use only
runtime standard libraries and isolated public schema-producing source from the
supplied installation. OpenClaw's already shipped TypeBox **1.3.3** source is
evaluated in a VM module graph; this adds no project/runtime dependency.

Go reads only the explicit source corpus, an optional explicit previous/verify
archive, and its runtime executable. The interpreter additionally loads its own
standard runtime files. Each helper receives source bytes over stdin; it cannot
open source files itself. Environment is replaced, HOME/TMPDIR/CWD point at one
disposable directory, and that directory is removed when the process finishes.
Helpers have no profile, config, state or credential inputs. Python uses `-I`
with `-S` (no site initialization) and an audit hook denying filesystem opens, network and subprocess operations
after standard-library initialization; selected AST expressions and named pure
producers run without platform imports. The standalone sanitizer's imports are
restricted to its standard-library allowlist. Node uses VM contexts without
process/filesystem/network APIs or dynamic code generation; the TypeBox linker
accepts only relative in-memory package modules. No agent entry point,
availability discovery, handler, plugin registration or CLI is executed.
The runtime executable and explicitly supplied public source are trusted inputs;
this command is not a general sandbox for hostile interpreters.

Errors are stable `platformschemas_*` codes; helper stderr is not forwarded.
Revision mismatch, symlinks/source escape, unresolved source layout, missing
runtime, malformed output and output collisions fail closed. Source changes
that alter schema construction can require a reviewed extractor update; tools
are not silently dropped to make generation succeed.
OpenClaw's tool factory inventory is checked against the source assembly;
new static producers enter the extracted selection, while unknown dynamic
producers fail for recipe review. Explicit off-by-default/injected exclusions
are documented in the archive's selection. Hermes selection follows source
`_HERMES_CORE_TOOLS` and its documented exclusions/bridge producers.

## Verification

Normal tests use a Go stub runtime and public sentinel source files:

```sh
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go test -count=1 ./scripts/platformschemas
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go test -race ./scripts/platformschemas
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go test -count=1 \
  -run 'Test(Hermes.*Archive|OpenClawSchemaArchivesAndWire)' ./internal/providers/googlegemini
```

Real-source reproduction is strictly opt-in. Set the source/runtime variables
to the physical public source/interpreter paths, and revision to the full SHA:

```sh
W8RO_HERMES_SOURCE=/absolute/hermes-agent \
W8RO_HERMES_RUNTIME=/absolute/hermes-python \
W8RO_HERMES_REVISION=d923a5eb487a17c0a68801bba9ef0f56c81040a8 \
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off \
go test -count=1 -v -tags hermes_e2e ./scripts/platformschemas

W8RO_OPENCLAW_SOURCE=/absolute/openclaw-package \
W8RO_OPENCLAW_RUNTIME=/absolute/openclaw-node \
W8RO_OPENCLAW_REVISION=0790d9f593ad30c940ed93b5872a8cf6d6f3cf8c \
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off \
go test -count=1 -v -tags openclaw_e2e ./scripts/platformschemas
```

These tests perform two independent extractions and compare schemas, manifests
and licenses with each other and the committed archive. Missing source/runtime
or different revision is a typed failure, never a skip. No opt-in runtime test
is part of ordinary CI; compile and vet them with `-tags 'hermes_e2e openclaw_e2e'`.
