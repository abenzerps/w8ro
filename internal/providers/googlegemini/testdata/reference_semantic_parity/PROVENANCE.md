# Request translation semantic fixtures


## Pinned reference

- Commit: `53c9069f175f373fcaa32b2814508c0e569252b2`
- Source: a pinned reference implementation (request translation and schema sanitization functions).
- Read-only oracle only. No external checkout is read at test run time; every file
  below is a static, secret-free, pinned snapshot checked into this repository.

## Scenarios

Three request shapes, each with an OpenAI-shaped source request
(`*_openai_request.json`, not consumed by Go tests, kept only for
reproducibility) and its pinned-oracle-derived expected Gemini
`generateContent` payload (`*_expected_gemini_request.json`):

- `no_tools`: a single user turn, no system message, no tools.
- `tools`: a system + user turn with one enabled tool declaration and no tool
  call yet (parameters carry no `default|maxItems|minimum|maximum`, so the
  schema keyword projection is a no-op here by design — this is the
  complementary "nothing to remove" case to the five-tool sentinel fixture in
  `../tool_schema_projection`).
- `continuation`: a completed single tool call/result followed by a final
  assistant turn, matching the shape routing/continuation tests already build
  with `putBatch`/`markCompleted`.

## How the goldens are used

`execution_strategy_test.go` builds the equivalent `app.ExecutionRequest` for
each scenario (the `continuation` scenario seeds a completed signature-store
record exactly as `TestCompletedContinuationReturnsToNormalRouterCandidates`
does), runs it through the production `translateExecutionRequestWithObservations`, and
compares the result to `*_expected_gemini_request.json` by JSON *value*
(unmarshal both sides, `reflect.DeepEqual`), not raw bytes.

The `continuation` comparison additionally strips any `thoughtSignature`
member: the pinned reference starts with an empty signature cache, while the
translator attaches the signature seeded for the completed tool call. Every
other field and array order is compared unchanged; object key order is ignored.
