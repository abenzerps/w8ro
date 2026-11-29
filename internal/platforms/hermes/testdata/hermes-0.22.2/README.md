# Hermes Agent v0.22.2 config regression fixture

Source: Hermes Agent, tracked `cli-config.yaml.example` and `LICENSE` at exact
revision `d923a5eb487a17c0a68801bba9ef0f56c81040a8` (MIT, copyright 2025 Nous Research).
The template is stored as deterministic `cli-config.yaml.example.gz`; decoding
reproduces the Git blob byte-exact, including upstream trailing whitespace. The
adjacent LICENSE is the original Git blob and retains the MIT notice.
They contain public template examples, not a user config or live credentials.

The template covers the quoted-comment lexer regression and the real platform
Inspect/Plan/Apply path. The optional Hermes loader test uses this same pinned
source revision in a disposable home without network access. It checks the actual
loader, parse-failure status, and provider normalization; runtime dependencies are
read-only and are never downloaded by the test.

The macOS opt-in probe is `TestHermes0222ConfigLoader`, selected explicitly with
`-tags evidence,hermes_e2e -run '^TestHermes0222ConfigLoader$'`. All four absolute
inputs are required: `W8RO_HERMES_SOURCE` (Git checkout at the revision above),
`W8RO_HERMES_PYTHON` (Python executable), `W8RO_HERMES_PYTHON_ROOT` (its runtime
root), and `W8RO_HERMES_DEPENDENCIES` (matching installed site-packages).
Missing inputs or a mismatched revision fail with a typed reason; the test never
runs a Hermes launcher or installs dependencies. The subprocess reads an exported
source snapshot under a deny-default, network-denied Seatbelt profile. Only the
disposable task boundary is writable. Normal and CI runtime tests omit these
opt-in tags; the superset compile still checks the probe.
