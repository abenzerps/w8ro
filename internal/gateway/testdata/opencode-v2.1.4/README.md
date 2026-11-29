# OpenCode v2.1.4 request corpus

- Client: OpenCode v2.1.4
- Commit: 68bc26b
- Source: OpenCode v2.1.4 vendor tree (read-only)
- Content: hermetic capture with isolated HOME/XDG, sentinel key, and fake gateway; no user data.
- Model: SENTINEL_HOST_MODEL is replaced with the test fixture host model before execution.

## Formats

| Format | File | Source |
|---|---|---|
| title | title.json | packages/core/src/plugin/agent.ts:19 |
| first_tool_turn | first_tool_turn.json | packages/ai/src/protocols/openai-chat.ts:801-807 |
| continuation | continuation.json | packages/ai/src/protocols/openai-chat.ts:520-551 |
| compaction_no_tools | compaction_no_tools.json | packages/core/src/session/compaction.ts:200-213 |
| compaction_with_tool_history | compaction_with_tool_history.json | packages/core/src/session/compaction.ts:200-213 |
| media_warning_user | media_warning_user.json | packages/core/src/session/model-request.ts:138 |
| subagent_child | subagent_child.json | packages/core/src/tool/plugin/subagent.ts:210 |
| execute_result | execute_result.json | packages/core/src/codemode/tool.ts:85 |
| plan_agent | plan_agent.json | packages/core/src/plugin/plan.ts:15 |
| tool_choice_none | tool_choice_none.json | packages/core/src/session/runner/llm.ts:221-239 |
