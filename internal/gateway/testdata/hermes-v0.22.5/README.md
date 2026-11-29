# Hermes v0.22.5 request corpus

- Client: Hermes Agent v0.22.5
- Commit: bf0203a794a07aac3ff764972ab9087baa4e4f4e
- Source: ~/.hermes/hermes-agent (v0.22.5, read-only tracked source)
- Content: synthetic sentinel values only; no captured request, credential, session, or user data.
- Model: SENTINEL_HOST_MODEL is replaced with the test fixture host model before execution.

## Formats

| Format | File | Source |
|---|---|---|
| developer_role | developer_role.json | agent/transports/chat_completions.py:354-360 |
| reasoning_content | reasoning_content.json | agent/message_sanitization.py:848 |
| image_part | image_part.json | agent/chat_completion_helpers.py:371 |
| user_name | user_name.json | agent/message_sanitization.py:106 |
| list_tool_result | list_tool_result.json | agent/message_sanitization.py:372 |
| parallel_tool_turn | parallel_tool_turn.json | agent/agent_runtime_helpers.py:396-405 |
| undefined_history_tool | undefined_history_tool.json | agent/agent_runtime_helpers.py:2978 |
| long_tool_session | long_tool_session.json | agent/context_compressor.py:574 |
