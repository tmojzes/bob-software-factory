# What the Bob gateway API does

Recorded on 2026-12-04 by direct HTTP probes with curl, before any harness
code existed, the way `docs/bob-probe.md` recorded the CLI's behaviour. The
key came from the owner; it is never printed or saved here. Total spend under
the owner's key: zero — every call that reached a model either failed before
billing (the public gateway's chat path, below) or was free (`model/info`).
The working chat completions ran on this sandbox's internal gateway under the
platform's own connection key, not the owner's.

## There are two gateways

| | public (Bob SaaS) | internal (this sandbox) |
|---|---|---|
| Base | `https://api.us-east.bob.ibm.com` | `https://litellm.cb.ete.res.ibm.com` (env `BOB_GATEWAY_URL` here) |
| Auth prefix | `apikey` | `Bearer` |
| Paths | `/inference/v1/model/info`, `/inference/v1/chat/completions` | `/v1/models`, `/v1/chat/completions` (LiteLLM standard) |
| Behind | Cloudflare + envoy | envoy |
| User-Agent | `bob-shell/<version>` required (from the opencode plugin; not re-tested whether the internal one cares) | accepted |

Both are LiteLLM underneath. The opencode plugin (public gateway, observed by
the owner) and this probe agree on the public gateway's validation quirks;
the internal gateway accepts the same OpenAI fields the public one rejects.
So the quirks are per gateway, not universal — the harness carries them as a
small per-gateway profile, not as constants.

## Public gateway: `api.us-east.bob.ibm.com`

- `GET /inference/v1/model/info` with `Authorization: apikey <key>` and
  User-Agent `bob-shell/2.1.0`: **200**, LiteLLM `data[]` with
  `model_name` and `model_info` (token limits, `supports_prompt_caching`,
  per-token costs all 0). Models at the time:

  | model | max in | max out |
  |---|---|---|
  | `premium` | 200000 | 64000 |
  | `premium-ide`, `premium-shell` | 270000 | 64000 |
  | `dev-sec-ops-premium`, `dev-sec-ops-premium-west`, `ultra` | 270000 | 128000 |
  | `fast`, `explorer` | 200000 | 64000 |
  | `wxO-model` | 1000000 | 64000 |
  | `background`, `security`, `openai/gpt-oss-20b`, `gpt-oss-20b` | 131072 | 131072 |

  `premium-shell` matches the owner's "bob agents with a 270k window".
- Auth is real and passed through untouched: a bogus key gets
  `401 {"error":"unauthorized","message":"API Key verification failed..."}`,
  no key gets `401 Authentication required`.
- `POST /inference/v1/chat/completions` **currently fails past auth**:
  `403 permission_error`,
  `litellm.AuthenticationError: BedrockException Invalid Authentication —
  "The security token included in the request is invalid."`, with LiteLLM's
  fallback from `premium-shell` to `premium` failing the same way. This is
  the gateway's own upstream credential failing, not the request: our auth
  was verified, and the identical body works on the internal gateway. Not
  known whether it is transient or needs team routing (`x-team-id` exists in
  Bob's client; a general key may need one). **Retry before relying on this
  path.**
- The opencode plugin's quirks for this gateway (still to re-confirm once
  chat works again): User-Agent must be `bob-shell/<version>`; `apikey`
  prefix; `tools[*].function.strict`, `reasoning_effort`, and
  `reasoning`/`reasoning_content` on messages are rejected with 422.

## Internal gateway: `litellm.cb.ete.res.ibm.com`

- `GET /v1/models` with `Authorization: Bearer <key>`: **200**, OpenAI
  shape. Model ids are RITS-style, most with ~1M context, e.g.
  `rits/deepseek-ai/DeepSeek-V4.1-Flash-1017`,
  `rits/ibm-research/granite-5.0-230b-preview-r261008a`,
  `rits/thinkingmachines/Inkling-2-Small`,
  `rits/meta-models/Muse-Spark-Open-816B-A42B-NVFP4`,
  `rits/nvidia/NVIDIA-Nemotron-3-Ultra-550B-A55B-NVFP4`.
- `POST /v1/chat/completions`: **200**, standard OpenAI response, served by
  vLLM behind LiteLLM.
- **Usage is reported** on every response:
  `usage.{prompt_tokens, completion_tokens, total_tokens}` plus
  `completion_tokens_details.reasoning_tokens` and
  `prompt_tokens_details.{cached_tokens, created_cache_tokens}` — prompt
  caching is supported and visible.
- **SSE streaming works**: `stream: true` returns `chat.completion.chunk`
  events; `stream_options: {include_usage: true}` is accepted. Reasoning
  arrives as `delta.reasoning_content` chunks before `delta.content`.
- **Tool calling works**: `finish_reason: "tool_calls"`,
  `message.tool_calls[]` with `function.name`, `function.arguments` (JSON
  string), `id`, `type`. And `tools[*].function.strict: true` is **accepted**
  here — no 422, unlike the public gateway.
- The bob CLI in this sandbox is pointed at this gateway (`BOB_GATEWAY_URL`)
  but cannot run a task against it: `Error: Request Failed. Not Found` —
  its task/admin endpoints are absent here. Irrelevant to the harness, which
  speaks chat completions only, but it explains why `bob run` fails in this
  sandbox while raw API calls work.

## What this means for the harness

1. Budgets in tokens are sound: usage comes back on every response,
   including cache hits. What does **not** come back is Bobcoins — the CLI's
   `session_costs` were the public gateway's task-system accounting, which
   raw chat completions bypass. Whether apikey traffic is still metered for
   billing upstream is not visible from outside; the owner should assume the
   harness's spend is not counted in any Bobcoin budget until told otherwise.
2. The gateway shim is a profile, not constants: auth prefix, path prefix,
   and the strip list differ per gateway. Two built-ins cover what is known:
   `bob` (public: apikey, `/inference/v1`, strips `strict`,
   `reasoning_effort`, `reasoning`/`reasoning_content`) and `litellm`
   (internal: Bearer, `/v1`, strips nothing observed).
3. The public gateway's chat path was broken at probe time (upstream
   Bedrock credentials). Everything else about it — auth, model list —
   worked. Re-probe before first real use; if it stays broken, the internal
   gateway is a working target today.
