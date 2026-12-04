# The factory on the Bob API: a custom harness

## Intent and why

Today the factory drives its agents by spawning `bob run` processes: one per
step, resumed by task id for the builder, read-only via tool-group flags, its
spend accounted in Bobcoins from Bob's result events. Everything the owner can
see of a job is the finished PR; everything the agents remember lives in files
the harness does not control.

The owner wants the factory to become its own harness: a Go program that talks
straight to the Bob gateway (the same API the Bob Shell client uses), runs the
agent loop itself, can be watched live, and keeps the agents — models with a
270k-token window and modest reliability — on the job across steps.

Three pains drive this, in the owner's words:

1. **It is hard to inspect what agents are doing.** The only readable artifact
   today is the finalized PR.
2. **The PR opens automatically.** The owner wants to inspect and refine
   *before* a PR exists, because the agents need handholding before their work
   is ready for one.
3. **Agents should feel continuous**, with standing jobs (building, reviewing,
   testing), rather than a fresh process per step — though the owner was unsure
   whether real process continuity is beneficial. (This design settles on
   logical continuity; see Standing agents.)

## Goals

- The factory calls the Bob gateway directly. No `bob run` process is spawned
  by the factory; the `bob` binary is no longer a runtime dependency of any
  factory command (it may stay installed for interactive use).
- Every agent turn, tool call and result is a live, watchable event, and is
  durably logged per step.
- Publishing is gated by a human: a job stops at a `ready` stage, the owner
  inspects the diff, reviews and check output, and only then is a PR opened.
- Agents have durable memory in three tiers (repo, per-agent job memory, fresh
  turn context) owned by the harness, inspectable and editable in a TUI.
- The owner can steer a running step with a note that lands in the agent's
  next turn.
- The engine — stages, rounds, protected paths, fresh checkouts, git and PR
  machinery, stuck taxonomy — keeps working, with its test suite.

## Non-goals

- No LLM manager: the Go engine stays the orchestrator. An agent that
  *suggests* dispatches can be added later as a worker.
- No auto-merge (unchanged from today), and no auto-publish by default.
- No change to engine semantics: rounds, limits on re-checking, protected
  paths, symlink rules, fresh-checkout checks, the stuck/rework table.
- The prompt factory (`prompt.md`) is untouched. The factory skill's commands
  keep working; its embedded text learns the ready gate (below) — show the
  diff, offer `factory publish` — which is a text update to what `factory
  skill` writes, not a new command. `spec` and `run` now need the key for the
  gateway instead of for the CLI, which is the same `BOB_API_KEY` either way.
- No multi-repo orchestration, no multiple concurrent `run`s per repo.

## Anti-goals

- A framework owning the pipeline. ADK (see Approaches) sits under the engine;
  it never becomes the engine.
- Agents writing long-term repo memory directly. A wrong model must not be
  able to poison what every future job is primed with.
- Long-lived agent processes holding context. A 270k window that fills with
  stale rounds is how these models lose track; the harness compacts between
  steps instead.

## Constraints

- **There are two gateways, both LiteLLM underneath, with different rules.**
  `docs/api-probe.md` (2026-12-04) has the evidence; in short:
  - the public Bob gateway, `api.us-east.bob.ibm.com` (what the owner's
    opencode plugin targeted): `Authorization: apikey <key>`, User-Agent
    `bob-shell/<version>`, paths under `/inference/v1`, and a validator that
    422s on `tools[*].function.strict`, `reasoning_effort`, and
    `reasoning`/`reasoning_content` replayed on messages. Its model list is
    `premium`, `premium-shell` (270k in / 64k out — the "bob agents"),
    `dev-sec-ops-premium`, `ultra`, `fast`, and more. Its chat-completions
    path was failing upstream (Bedrock credentials) at probe time — re-probe
    before first real use.
  - the internal gateway this sandbox is wired to,
    `litellm.cb.ete.res.ibm.com`: standard OpenAI — `Bearer` auth, `/v1`
    paths, no field stripping needed (`strict` is accepted), RITS model ids
    with ~1M context.
  Both report usage on every response, including prompt-cache fields, and
  both support SSE streaming and tool calling. So the differences live in a
  small per-gateway profile, not in code paths.
- **270k-token context, modest models.** Context construction is a safety
  feature: prime small, compact between steps, keep turn context fresh.
- **ADK Go** (`google.golang.org/adk/v2`) requires Go 1.26.11+; the repo
  already requires Go 1.26+. Its OpenAI model (`model/openaimodel`) wraps the
  official openai-go SDK and takes `ClientConfig{BaseURL, APIKey, HTTPClient,
  API}` — `API: APIChatCompletions` is mandatory here (the zero value selects
  the Responses API, which this gateway does not speak).
- The key stays out of everything the agents run: today `BOB_API_KEY` reaches
  every command Bob runs; in this design the runtime holds the key in memory
  only, and the builder's bash tool runs without it. (An improvement on
  today, not a regression.)
- Durable state stays in `~/.local/state/factory/<repo>/<id>/` (or
  `$XDG_STATE_HOME`), files first, no database.

## Approaches

1. **Keep the engine, ADK underneath (chosen).** Replace `internal/bob` with
   an in-process agent runtime on ADK; adapt the `engine.Bob` seam; add the
   human gate, memory tiers and TUI as new parts. What survives: stages and
   transitions, rounds, protected paths, checkouts, git/gh machinery, the
   engine test suite — all transport-agnostic, which is what the seam was for.
2. **Clean-room v2 engine, still Go code, ADK underneath.** Attractive if the
   accumulated weight (JS package-manager forensics, probe machinery, stuck
   taxonomy) were unwanted; but that weight is what keeps unreliable agents
   out of trouble, and a rewrite re-earns it. Rejected.
3. **ADK or Genkit as the engine.** Rejected: the spine is a durable state
   machine whose gates sit at a human for days (spec approval, PR review) and
   must survive restarts; ADK sessions are conversation event logs, Genkit
   flows are in-process pipelines. Most of the engine (git, checkouts,
   protected-path globs, gh, budgets) has nothing to do with LLMs. And an LLM
   manager hands the safety system to the thing it protects against.

Between the frameworks (for the substrate under the engine): **ADK over
Genkit**. Genkit is flow-shaped — it wants to own the pipeline, which competes
with the engine — and its agents API is preview with promised breaking
changes; its web dev-UI is redundant with the TUI. ADK's shape (agents with
tools, runners emitting a stream of events per turn) maps onto this factory
directly, and the event stream is exactly what the TUI renders. Both wrap the
openai-go SDK and accept a custom HTTP client, so the gateway shim is
identical work under either.

## Design

### Architecture

New and changed packages:

```
internal/gateway    Bob gateway client: the shim transport + error mapping
internal/runtime    the agent runtime: ADK agents, tools, the step loop
internal/tools      the tool set (read/write/edit/glob/grep/bash) + enforcement
internal/memory     the three memory tiers: files, priming, compaction
internal/tui        the Bubble Tea front end (`factory tui`)
internal/engine     unchanged role; the Bob seam becomes the Step seam
internal/bob        retired (facts and probe docs remain as history)
```

`internal/proc` keeps serving checks, git and gh — it no longer spawns bob.
`internal/fakebin` keeps faking git/gh; a fake gateway (below) takes over the
bob side of the tests.

### The gateway shim

One `http.RoundTripper` in `internal/gateway`, wrapping the transport that
ADK's openaimodel receives via `ClientConfig.HTTPClient`. What it does is
driven by a gateway profile — data, not code paths, because the two known
gateways differ (see constraints):

- `bob` (the default): base `https://api.us-east.bob.ibm.com`, paths under
  `/inference/v1`, `Authorization: apikey <key>`, User-Agent
  `bob-shell/<version>` (read from `bob --version` at startup when the CLI
  is installed, else a pinned default, else a `gateway.user_agent` config
  override), and a body rewrite that drops `tools[*].function.strict`,
  `reasoning_effort`, and `reasoning`/`reasoning_content` on messages;
- `litellm`: base from `BOB_GATEWAY_URL` or config, `/v1` paths, `Bearer`
  auth, no body rewrite.

The credential comes from `BOB_API_KEY` in either case (the key is what
differs, not the variable). A third gateway is a new profile entry in a
table, not a new transport.

Status-code error mapping (replacing today's translated-string matching):
401/403 → key rejected; 402 → credit exhausted; 429 → rate limited (back off
and retry within the step's wall-clock budget); 5xx and HTML (Cloudflare)
pages → unavailable. These map onto the engine's existing error taxonomy
(`ErrUnavailable` and friends) so the halt/retry logic survives unchanged.

### The agent runtime and the engine seam

The `engine.Bob` interface becomes a step seam (exact shape is the builder's
to settle; this is the required meaning):

```go
type Step struct {
    Agent    string        // "spec-writer", "builder", "reviewer-<name>", "tester"
    Dir      string        // the clone or verify checkout the tools act on
    Prompt   string        // the step's instructions (existing templates)
    ReadOnly bool          // read-only tool set for reviewers and tester
    Limits   Limits        // tokens, turns, wall clock
    Steer    <-chan string // owner notes, injected at the next turn boundary
}
type StepResult struct {
    Final string
    Usage Usage // tokens in/out, model calls — from the API when it reports
}
```

No task ids (the harness owns session files), no PID files (no child
processes), no Bobcoins (see Budgets). Each step is a fresh ADK session whose
first user message is the priming: the agent's `memory.md`, the slice of
`repo.md` for its role, and the step's prompt. Reviewers and the tester keep
the read-only tool set; only the builder gets write and bash tools.

**The tester** is the agent behind the owner's "jobs like testing". Checks
stay exactly what they are — shell commands the engine runs in the fresh
verify checkout; nothing about checking changes. When they fail, the tester
(a read-only agent) reads the output and writes a plain-language digest —
what failed, why, where to look — into the round, which goes to the builder
with the findings. It slots into the existing checking stage; no new stage.

The Step carries the spec's named protected-path allowances (the same list
the engine's post-hoc check reads), so tool-level enforcement is spec-aware:
a write to a protected path is refused unless the approved spec names it.
The engine's post-hoc check stays the authority.

The runtime emits one event per model call, tool call and tool result, and
per final message. Events go to (a) an in-process bus when a TUI is attached
and (b) an append-only JSONL file per step under the job's `rounds/` — the
same place Bob's logs live today — so any later viewer replays the step.
That file is the step's complete conversation — messages, tool calls and
results, written as they happen — not just a display log: it is what an
interrupted step resumes from. A `run` killed mid-step continues the step on
its next start by replaying the transcript into the new session (this
replaces task-id resume). A transcript that is unusable, because the kill
caught it mid-write, starts the step fresh, primed with memory and told that
earlier work may exist — today's fallback, unchanged.

If ADK's session or runner model fights the harness (compaction, priming,
steering), the retreat is a hand-rolled loop over openai-go inside
`internal/runtime` — contained in one package, decided before any other part
adapts to ADK internals.

### Tools and enforcement

`internal/tools`, used by the runtime, never by the engine directly:

- `read_file`, `write_file`, `edit_file` (exact-string replace), `glob`,
  `grep`, `bash`.
- `bash`: working directory pinned to the step's `Dir`, wall-clock timeout,
  environment without `BOB_API_KEY`, output capped.
- writes and edits are refused on protected paths the approved spec does not
  name — defense in depth ahead of the engine's existing post-hoc
  protected-path check, which stays the authority. The spec's named
  allowances travel with the Step (see the runtime section), so the
  documented flow — "name the path in the spec and approve that" — keeps
  working at the tool level too.
- a `notes` tool lets an agent append to its own `memory.md` during a step.

### Standing agents: logical continuity

Agents have durable identity and memory, not long-lived processes. Per job:

```
<state>/factory/<repo>/memory/repo.md        cross-job, human-owned
<state>/factory/<repo>/memory/learned.jsonl  raw suggestions
<state>/factory/<repo>/<id>/agents/<name>/memory.md
<state>/factory/<repo>/<id>/agents/<name>/turns/   per-step session JSONL
```

A reviewer that flagged something in round 1 is primed with its own round-1
memory in round 2; the builder resumes with its plan and what it learned. The
manager is Go code; "standing" is what the TUI shows and what the memory
files hold, not a process that stays alive.

### Memory: three tiers and curation

- **Repo memory** (`memory/repo.md`): what the factory knows about the repo —
  conventions, gotchas, "tests need network", "never touch gen/". Primed into
  every agent. Human-owned: edited in the TUI, or by hand.
- **Learned** (`memory/learned.jsonl`): the harness appends suggestions from
  signal that is already vetted and needs no interpretation — the owner's
  rework and reject notes, and stuck reasons. The TUI offers them for
  one-key promotion into `repo.md`. Agents never write here. Detecting
  reviewer findings that repeat across jobs (cross-job aggregation) is out of
  v1: the TUI shows each job's findings, and the owner promotes what repeats;
  a detector can be added later behind the same file.
- **Agent memory** (`agents/<name>/memory.md`): the working memory, written
  by the agent through the `notes` tool, plus a deterministic per-turn log the
  harness appends (tool calls, files touched, final message). Between steps,
  compaction drops the raw turn log and keeps the notes and verdicts — no
  model call needed for v1; a summarizing pass can come later behind the same
  interface.

### The human gate before publishing

A new stage `ready` sits between the reviews passing and publishing: the
engine has its proof (the checked commit, the passing reviews), `run` leaves
the job there, and `status` lists it as needing the owner. `factory publish
<id>` — or one key in the TUI — runs the existing publish step. A config
`auto-publish: true` restores today's behavior for anyone who wants it.
Everything else about publishing (proof, no force-push, base-branch moves) is
unchanged.

`ready` is a needs-you state like `pr-open`: a `run` that leaves a job there
continues with the other jobs; it does not halt. Rework from the ready gate
behaves like any rework: the job goes back to the builder with the owner's
note, rounds and the token budget renew, and because the builder will make a
new commit, the checks and reviews run again for it (the existing
reviewed-head semantics — the passed round stays in the job's history but
counts for no new commit).

### The TUI

`factory tui`, Bubble Tea, same binary. Views:

- **Jobs**: the `status` table, live.
- **Job**: stage, rounds, findings, stuck reasons.
- **Agent**: live turns of one running agent — model calls, tool calls and
  results streaming as they happen; past steps replayed from the JSONL.
- **Ready gate**: the diff, every review, the check output, and the publish /
  rework / drop actions.
- **Memory**: `repo.md` in an editor; `learned.jsonl` items with a one-key
  promote.
- **Steering**: while a step runs in this process, typing a note sends it
  down the step's `Steer` channel; it lands in the agent's next turn.

The TUI embeds the engine (start and stop `run` from inside it) and can also
tail a headless `factory run`'s JSONL read-only; steering a headless run is
not in v1. Headless output (engine's `Out` lines) is unchanged.

### Budgets

Bobcoins retire. Limits become tokens, turns and wall clock:

```yaml
limits: { rounds: 2, step-timeout: 45m, step-tokens: 400000,
          step-turns: 200, job-tokens: 2000000 }
```

`step-cost`/`job-cost` (Bobcoins) are removed; the strict config reader
errors on them with a line saying what replaced them. Usage comes from the
API's own reporting — the probe confirmed it on every response, standard
fields plus cache hits (`cached_tokens`, `created_cache_tokens`). One
caveat the probe surfaced: Bobcoins were the gateway's *task-system*
accounting, which raw chat completions bypass — the harness's spend is not
counted in any Bobcoin budget, and whether it is metered for billing
upstream is not visible from outside. The TUI shows per-job and per-step
token totals so the owner always sees what is being spent. Turn and
wall-clock limits are enforced by the harness regardless.

### Config

`.factory.yml` (and local `factory.yml`) gains:

```yaml
gateway:
  profile: bob                           # bob (default) or litellm
  base: https://api.us-east.bob.ibm.com   # optional; the profile's default
  user_agent: bob-shell/2.1.0             # optional; default is probed
models:
  builder: <model-id>                     # required
  reviewer: <model-id>                    # required
  spec-writer: <model-id>                 # optional; defaults to reviewer's
  tester: <model-id>                      # optional; defaults to reviewer's
auto-publish: false
```

Model ids are config because only the owner knows what the gateway serves;
the probe lists what it finds. The credential stays `BOB_API_KEY` in the
environment, held in memory by the runtime, given to no child process.

### The probe

Done, ahead of the plan, on 2026-12-04 — results are in `docs/api-probe.md`.
What it settled: two gateways with different auth, paths and validation
quirks (now profiles, above); the model lists on both (`premium-shell` and
friends on the public one, RITS ids on the internal one); usage reported on
every response, including cache fields; SSE streaming and tool calling work
on both; `strict` is rejected by the public gateway and accepted by the
internal one. What it left open: the public gateway's chat-completions path
was failing upstream (Bedrock credentials) at probe time — transient or
team-routing, not our request. Re-probe it before first real use; if it
stays broken, the internal gateway works today.

### Testing

- A **fake gateway**: an `httptest` server speaking chat-completions with the
  same validator quirks (422 on `strict`, `reasoning_effort`, reasoning
  parts) and scriptable responses, streaming included. It replaces fakebin's
  bob role; engine tests run against a fake runtime as they run against a
  fake Bob today.
- Engine tests for stages, rounds, protected paths and publishing keep
  running, plus new ones for the `ready` gate.
- Runtime tests: shim body-rewriting, steering injection at turn boundaries,
  read-only enforcement, budget and turn limits, error mapping.
- TUI: thin — views render from recorded event JSONL; no engine in TUI tests.

## What's left to the builder

- Exact ADK v2 API usage and pin; where its runner's events map onto the
  harness's event types; the contained-retreat tripwire (see the runtime
  section).
- The Step interface's exact shape and how `runBob`/`callBob`/`withinLimits`
  adapt; how reviewer concurrency shares the token budget (today they share
  Bobcoins equally — same rule in tokens).
- Tool schemas and output caps; the edit tool's failure modes (no match, many
  matches) as tool results, not errors.
- The tester's prompt template, beside the existing ones in
  `internal/prompt`.
- JSONL event format and the TUI's component layout.
- Compaction rules: what a turn log keeps and drops; the priming template per
  agent role.
- Migration: in-flight jobs at cut-over are finished by the previous binary
  or dropped; no in-place migration of job state.
- Docs: `docs/factory.md` rewritten for the gateway (install drops the bob
  CLI requirement, gains the key-for-gateway wording), a new "Watching and
  steering" section, the `ready` stage in the stages table.
