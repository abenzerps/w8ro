# Hermes v0.22.2 tool-schema archive

Source: NousResearch/hermes-agent, revision
`d923a5eb487a17c0a68801bba9ef0f56c81040a8`, MIT, copyright 2025 Nous Research.
The upstream MIT notice is retained in [LICENSE](LICENSE). Runtime code from
Hermes is not linked or imported by w8ro. Tests read only [schemas.json](schemas.json).

These are source-derived candidate parameter schemas, processed by this exact
revision's `tools/schema_sanitizer.py::sanitize_tool_schemas`. They represent
the sanitized OpenAI function-parameters format, rather than the unsanitized
registration constants. They are not a captured live request, an availability
claim, or a guarantee that all candidates are sent in every session.

Selection and deterministic generation recipe:

1. Verify the source HEAD is the revision above, and the source files below
   match that revision. Read tracked source only; do not import `model_tools`,
   registry discovery, installed entry points, config loaders, or user profiles.
2. Parse `toolsets.py` with Python `ast`. Take `_HERMES_CORE_TOOLS` in source
   order, excluding the 14 `kanban_*` entries: the default-off `kanban` toolset
   is not selected. Assert exactly 37 unique names. Preserve candidates gated
   later by backend availability, portal eligibility, and tool deferral.
3. For each selected name, extract the `parameters` expression from its schema
   definition. The record's `source` gives the exact source path. Search direct
   `tools/*.py` definitions plus `tools/computer_use/schema.py` and
   `tools/connectors/tool.py`. Evaluate only literals, source constant
   assignments, and the explicitly isolated pure producers below. Do not run
   module-level imports, tool registration, handlers, availability checks, or
   external services. An unresolved expression is a generation failure.
4. Isolate pure helpers `_p` and `_op_schema` for `delegate_task` and
   `skill_manage`. Load the schema constants they reference from the same source
   module. For source interpolation use `FOREGROUND_MAX_TIMEOUT=600` (the
   source default of `TERMINAL_MAX_FOREGROUND_TIMEOUT`) and
   `DEFAULT_READ_LIMIT=2000` (`tools/file_operations_common.py`). Do not consult
   environment variables.
5. Isolate the dynamic producers with these source-default inputs:
   - `build_execute_code_schema`: source `SANDBOX_ALLOWED_TOOLS` and
     `_TOOL_DOC_LINES`, explicit mode `local`; do not call `_get_execution_mode`.
   - `_build_dynamic_image_schema`: use `image_generation_catalog.py::_model`
     and `FAL_MODELS[DEFAULT_MODEL]`, where `DEFAULT_MODEL` is
     `fal-ai/flux-2/klein/9b`. Supply the corresponding default FAL capabilities:
     text+image, 9 reference images, upscale supported, no creative controls.
     Do not call backend/config/plugin capability discovery.
   - `delegate_task`: source `_build_tasks_param_description` with
     `_DEFAULT_MAX_CONCURRENT_CHILDREN=10`; source default
     `independent_completions=False` removes `group` from tasks item properties,
     as `_build_dynamic_schema_overrides` does. Function-level descriptions are
     not archived.
   - `text_to_speech` and `cronjob_manage`: call the source pure
     `_output_path_description` / `_script_description` with the source's literal
     `the profile HERMES_HOME`. This corrects the earlier recipe's inaccurate
     `~/.hermes` description; the archived parameter values already used the
     source literal. No profile loader runs.
6. Isolate `tools/tool_search.py::_bridge_schema`, `_search_description`, and
   `bridge_tool_schemas`; take the name constants from
   `tools/tool_search_catalog.py`. Call `bridge_tool_schemas(37)` with default
   `listing=None`, `listing_form=""`, `connections_granted=False`. Assert three
   definitions (`tool_search`, `tool_describe`, `tool_call`). Listing changes
   function descriptions; descriptions are excluded from this parameter archive.
7. Execute the unmodified `tools/schema_sanitizer.py` in an isolated namespace.
   It uses only Python standard-library imports. For each candidate/bridge call
   `sanitize_tool_schemas([{"type":"function","function":{"name":name,
   "parameters":parameters}}])[0]["function"]["parameters"]`.
   Do not substitute `agent/gemini_schema.py` provider preparation: w8ro's
   Google normalizer is the subject under test.
8. The [maintenance command](../../../../../scripts/platformschemas/README.md)
   writes the shared Go canonical format: fixed envelope fields
   `source_revision`, `schemas`; record fields `kind`, `name`, `source`,
   `parameters`; sorted keys within all free JSON objects. Decode with
   `UseNumber`, write literal UTF-8/HTML, indent 2 and one final LF. Keep source
   selection order followed by bridge order. Assert 37+3=40.
   Numeric/default/config input is entirely public source or explicit literals;
   no credentials, environment snapshots, config, or state are collected.

`TestHermes0222SchemaArchiveAndWire` asserts revision, unique identities, exact
37/3 counts, core acceptance, provider preparation, and all 40 declarations on
`parametersJsonSchema` with legacy `parameters` absent. It reports compact UTF-8
byte, depth, and node maxima. [normalization_goldens.json](normalization_goldens.json) contains independent
expected results for `terminal`, `skill_manage`, `browser_cdp`, `memory`, and
`tool_call`: start from their sanitized archive parameters, apply only the
normalization contract rules at schema positions (in these five ref-free examples,
remove empty required and map schema-valued true to an empty object; retain all
constraints), then serialize with the same UTF-8/indent/LF recipe. These goldens
are not generated by the production Go normalizer. Synthetic goldens also cover
exact minimal normalization; the historical rejected-schema corpus checks preserved constraints.
The key-ordering migration rewrites only object key ordering in `schemas.json` under that shared rule.
`TestHermesArchiveCanonicalMigrationSemanticIdentity` pins the pre-migration
decoded JSON identity; the earlier tests and independent normalization goldens remain
unchanged. [manifest.json](manifest.json) records public source paths/hashes,
the exact revision and the installed Hermes Python 3.14.7 executable path/version.
The command's opt-in `evidence,hermes_e2e` test makes two independent source
extractions and verifies byte-exact equality with this canonical archive and
manifest; missing source/runtime or a different revision fails instead of skipping.
