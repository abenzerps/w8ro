# OpenClaw 2026.7.1-2 tool-schema archive

Source: installed `openclaw` npm distribution **2026.7.1-2**, full recorded
revision **0790d9f593ad30c940ed93b5872a8cf6d6f3cf8c** (`0790d9f`).
`package.json` and `dist/build-info.json` agree on the version. The extraction
read package source/distribution files only; no actual OpenClaw configuration,
state, credentials, agent invocation or network request was read or performed.
This is a source-derived dispatch-schema regression corpus, not a live capture
or a claim about which tools any particular user's session enables.

## Selection

The source assembly path is `dist/agent-tools-BD8WL7ny.js::createOpenClawCodingTools`:
base `createCodingTools` contributes read/write/edit (bash is replaced by exec),
and exec/process use `dist/bash-tools.schemas-DSAIk_o8.js`.
`dist/openclaw-tools-KulZ1cdH.js::createOpenClawTools` supplies the regular
non-embedded local-agent built-ins. `dist/cron-tool-C9qaFGtt.js` supplies cron.
Each record's `source` identifies the package-relative file and exact schema
constant/pure producer; all consumed source paths and SHA-256 values are in
[manifest.json](manifest.json).

The fixed 30-candidate selection includes the regular built-ins and their
credential/backend/policy-dependent candidates: message, goal tools,
skill_workshop, update_plan, web_search/fetch, image, pdf and media generation.
Availability checks do not run. These candidates can be omitted by a real
session's capabilities or policy. `sessions_spawn` uses source-default local
availability (`acpAvailable=false`, `threadAvailable=false`); video generation
uses `includeAudioReferences=false`. Message follows the config-present local
path with no configured channel plugins: source `listAllMessageToolActions`
starts with `send,broadcast`; channel actions are empty and presentation,
delivery-pin and best-effort capabilities are false. Its pure
`buildMessageToolSchemaFromActions` producer runs with those explicit inputs.
The config-absent `MessageToolSchema` fallback is not a dispatch claim: that
fallback's upstream action list repeats `set-profile` and fails core's existing
duplicate-enum structural rule. No plugin tools,
injected crestodian tool, opt-in tool-search controls/transcripts, heartbeat-triggered tool,
OpenAI-only apply_patch, or read-only alternative coding profile is claimed.
Changing these source construction choices requires explicit archive review.

[raw_schemas.json](raw_schemas.json) contains the unmodified parameter objects
from those source expressions, before provider preparation.
[schemas.json](schemas.json) contains the same ordered 30 names after the
installed package's `@openclaw/ai` `normalizeToolParameterSchema` path with
`modelProvider="w8ro.com"`, `modelCompat={toolSchemaProfile:"gemini"}`.
Thus it includes the cleanup used on that provider profile before dispatch.
The w8ro Google projection is not used to generate either archive.

## Reproduction

1. Obtain the already installed public package directory and its own Node
   executable. Do not invoke the OpenClaw CLI or its config/state loaders.
2. Run the [maintenance command](../../../../../scripts/platformschemas/README.md)
   from the repository root, using a fresh absolute output directory:

   ```sh
   GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go run ./scripts/platformschemas \
     --platform openclaw --source /absolute/openclaw-package \
     --revision 0790d9f593ad30c940ed93b5872a8cf6d6f3cf8c \
     --runtime /absolute/openclaw-node --out /absolute/new-archive
   ```

3. The custodian validates package/build revision, reads public files, and passes
   their bytes to the isolated Node helper under disposable HOME/CWD. Pure
   schema expressions, their source dependencies, and the shipped TypeBox source
   execute without importing platform entry points or running handlers.
4. Go canonicalizes the result with the single rule documented by the command,
   writes both schema sets, source/runtime/helper provenance, and license notices.
   Repeat into a second fresh output directory and compare bytes, or use
   `--verify /absolute/committed-archive` instead of `--out`.
5. Run `TestOpenClawSchemaArchivesAndWire` and the opt-in reproduction command
   documented by the maintainer README. Normal tests assert all 30+30 schemas'
   core admission, Google projection and full `parametersJsonSchema` wire output.
   They assert compact UTF-8 maxima: prepared **8218 bytes / depth 11 / 404 nodes**;
   raw **9606 bytes / depth 14 / 526 nodes**, with root depth/node count one.

The tested runtime is Node **26.5.0**; its explicit path is recorded in the
manifest. OpenClaw and its bundled `@openclaw/ai` sources are MIT; their notices
are retained in [LICENSE](LICENSE) and [LICENSE.ai](LICENSE.ai). Shipped TypeBox
1.3.3 is MIT, notice in [LICENSE.typebox](LICENSE.typebox). No runtime dependency
or platform handler code is linked into w8ro; ordinary Go tests read JSON only.
