# Tool-schema projection fixtures


## Pinned reference

- Commit: `53c9069f175f373fcaa32b2814508c0e569252b2`
- Source: a pinned reference implementation (schema sanitization function).
- Read-only oracle only. No external checkout is read at test run time; both files
  below are static, secret-free, pinned snapshots checked into this repository.

## Files

- `input_schemas.json`: a five-tool sentinel fixture (`manage_records`,
  `update_profile`, `configure_alerts`, `sync_settings`, `search_items`) whose
  accepted, frozen-representable JSON Schema parameters carry exactly 12
  `default`, 1 `maxItems`, 1 `minimum`, and 1 `maximum` keyword occurrences
  (15 total), including one `default` nested under an `items` schema node
  (`manage_records.tags.items`) and two properties literally named `default`
  and `minimum` (`manage_records.default`, `configure_alerts.minimum`) to prove
  property names are never treated as schema keywords.
- `expected_projected_schemas.json`: the same five schemas after running the
  pinned commit's `sanitize_json_schema` over `input_schemas.json` as a
  one-time oracle. On this fixture the pinned sanitizer's behavior coincides
  exactly with the narrower `omitted_google_schema_keyword` projection
  (remove only `default|maxItems|minimum|maximum` at the schema-node level,
  recursing through `properties` values and `items`) because the fixture
  contains no other pinned-unsupported keyword.

## How the goldens are used

`execution_strategy_test.go` decodes `input_schemas.json`, runs each schema
through the production `projectGoogleToolSchema` function, and asserts the
result is semantically equal (JSON value equality, not byte order) to the
corresponding entry in `expected_projected_schemas.json`. It also asserts the
exact keyword-removal counts (12/1/1/1) against the fixture and that every
`properties` key is preserved, including the two keyword-named properties.
