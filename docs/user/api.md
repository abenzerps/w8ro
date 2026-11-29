---
title: Local API
description: Use the local OpenAI-compatible HTTP API, headers, and errors.
---

w8ro serves an authenticated OpenAI-compatible HTTP API on local loopback for connected tools and scripts.

## Address and authentication

- **Base URL:** `http://127.0.0.1:8765/v1` (`http://localhost:8765/v1` also works; `[::1]:8765` binds when IPv6 loopback is available).
- **Auth:** `Authorization: Bearer <key>` on all `/v1` and `/v1/*` routes using a platform or general key ([API keys](api-keys.md)). Invalid or missing keys return `401` (`gateway_unauthorized`).
- **`Host`:** exact `127.0.0.1:8765`, `localhost:8765`, or `[::1]:8765`; other hosts return `403` (`permission_denied`).

## Endpoints

| Route | Behavior |
|---|---|
| `GET /v1/models` | Lists serving model IDs matching [`w8ro models list`](cli.md#models-list). |
| `POST /v1/chat/completions` | Chat completions with text, `image_url`, and function tools. |
| `GET /healthz` | Unauthenticated, secret-free health JSON at `http://127.0.0.1:8765/healthz`. |

Pass a model `id` from `GET /v1/models` in `model` ([Models](models.md#choose-a-model-in-a-tool)). When the catalog needs attention, `GET /v1/models` sets `W8-Model-Catalog-Refresh-Required: true` or `W8-Model-Catalog-Identity-Conflict: true`.

Authenticated requests to unsupported `/v1` or `/v1/*` routes return `404` JSON (`type`: `"invalid_request_error"`, `code`: `"unsupported_endpoint"`) with `Cache-Control: no-store`, without redirecting or reflecting the request path.

## Request support and limits

- **Streaming and tools:** supports non-streaming and SSE (`stream: true`, `stream_options.include_usage`), function tools, and matching tool results.
- **Images and size:** `user`/`tool` messages accept `image_url` (base64 `data:` or HTTP(S)) within a 50 MiB body limit (`request_too_large`). Error codes: `invalid_image`, `image_input_unsupported`, `image_url_unsupported`, and `unsupported_content` (audio or other types).
- **Parameters:** unrecognized top-level fields are ignored; non-null `response_format` returns `unsupported_response_format`. Some recognized fields have limited support: e.g. `n` > `1` or `logprobs: true` returns `unsupported_parameter`.

## Errors

`/v1` errors return `{"error": {"message", "type", "code"}}` without raw provider payloads or credentials (for example, `403` `permission_error` with `code: "account_restricted"` when no unrestricted account can serve the request). Mid-stream failures send a terminal `event: error` and close without `[DONE]` ([Routing](routing.md)).

To inspect JSON error bodies with `curl`, omit `-f`:

```sh
curl -i -sS http://127.0.0.1:8765/v1/models -H 'Authorization: Bearer <api-key>'
```
