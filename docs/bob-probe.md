# What Bob 2.1.0 does in headless mode

Recorded by running `scripts/probe-bob.sh` against Bob Shell 2.1.0 in throwaway Go repos. Every task used `bob run --format stream-json --trust --command-security --max-turns 10` with `--max-cost 1` (probe 5: `0.0001`), the prompt on stdin, and a `BOB_API_KEY` in the environment (probe 6: unset, empty `HOME`). Total spend for the run was about 0.4 Bobcoins.

Answers marked "from code" were read from Bob's bundled JavaScript and not observed. Timestamps are dropped from the quoted lines and task ids are shortened.

`internal/bob/facts.go` holds the four facts the program relies on:

| Fact | Value | Basis |
|---|---|---|
| `ResumeWorks` | true | observed (probe 2) |
| `CostCumulativeOnResume` | true | observed (probe 2) |
| `MaxCostCumulativeOnResume` | true | from code, not observed |
| `CostReadable` | true | observed (probes 1-5) |

## Probe 1: stdin, task id, final text

**Does stdin work?** Yes. The prompt piped on stdin was used (first event is the user message). `bob run` joins its argument prompt and stdin with a newline; stdin is only read when it is not a terminal.

```
{"type":"message","role":"user","content":"Reply with exactly: VERDICT: PASS"}
```

Caution for the runner: a background job in a non-interactive shell gets `/dev/null` as stdin. An earlier attempt of ours failed with `Error: Invalid --prompt: Too small: expected string to have >=1 characters` for that reason, before reaching the model.

**Is `result.stats.task_id` present?** Yes, in the final `result` event, and only there. There is no start or init event, so a run that is killed leaves no task id.

```
{"type":"result","status":"success","stats":{"task_id":"12b89f8c...","duration_ms":4438,"session_costs":0.044806,"max_cost":1,"tool_calls":0}}
```

**What is the final text?** The `message` events are streamed fragments, not whole messages. The final text is the concatenation, in order, of the assistant `message` events without `"isReasoning":true` that come after the last `tool_use`, `tool_result` or user event. Reasoning fragments come first and carry the flag:

```
{"type":"message","isReasoning":true,"role":"assistant","content":"This"}
...
{"type":"message","role":"assistant","content":"VER"}
{"type":"message","role":"assistant","content":"DICT: PASS"}
```

Joined: `VERDICT: PASS`. Fragments can split a word or a line (probe 5 got `VERDICT: PAS` + `S`), so join them with no separator.

## Probe 2: resume, cumulative cost

**Does resume work across processes?** Yes. The second process, started with `--resume <task_id>` in the same directory, answered `heron`. Resume replays the earlier user messages as events before the new answer (user messages only, not the earlier assistant replies).

```
first:  {"type":"result","status":"success","stats":{"task_id":"3902126b...","session_costs":0.044636,...}}
resume: {"type":"message","role":"user","content":"Remember the word heron. Reply with the single word: ok"}
        {"type":"message","role":"user","content":"What was the word I asked you to remember? Reply with that single word."}
        {"type":"message","role":"assistant","content":"heron"}
        {"type":"result","status":"success","stats":{"task_id":"3902126b...","session_costs":0.089478,...}}
```

The task id stays the same on resume.

**Is `session_costs` cumulative?** Yes: 0.044636 after the first run and 0.089478 after the resume (the second run alone cost about 0.0448).

**Is `--max-cost` compared with the cumulative cost?** Yes (from code, not observed). `session_costs` in the `result` event is the task's own running total, and the task's total is saved with the task and restored on resume (`toSerializable` saves `costs`, `fromSerializable` restores them). The limit test in `shouldLoop()` is `this.maxCost && this.costs.cost >= this.maxCost`, which uses that same total. The limit itself is not saved: a resumed task takes `--max-cost` from the new command line (`maxCost` is not in `toSerializable`). Resume with the same task id and a fresh `--max-cost` therefore counts the earlier spend.

## Probe 3: reviewer tool limits

**Were both files absent?** Yes. With `--disable-tool-groups edit,execute,mcp,browser,subagent,subtask,mode`, asked to create `x.txt` and run `touch y.txt`, neither file exists (`x.txt absent`, `y.txt absent`). The result shows `"tool_calls":0`, and Bob said:

```
I can't do either part of this request. My tools in this session are read-only: listing, reading, searching and IBM docs lookup. I have no tool for creating or writing files, and none for running shell commands.
```

So a reviewer started this way keeps read tools and cannot edit or execute.

## Probe 4: `--command-security` and normal Go work

**Does it allow all four commands?** Yes, none was blocked. `go test -race ./...`, `task test` and `git add -A` ran and succeeded. `git commit -m x` ran and exited 1 with `nothing to commit, working tree clean`: our probe left a clean tree, which is a flaw in the probe, not a block. The script now changes a tracked file before probe 4 (not re-run, since no command was blocked and credit is limited).

```
{"type":"tool_use","tool_name":"execute_command","tool_id":"tooluse_rHKx...","parameters":{"command":"go test -race ./...","timeout_seconds":120}}
{"type":"tool_result","tool_id":"tooluse_rHKx...","status":"success","output":"ok  \texample.com/toy\t1.845s"}
{"type":"tool_result","tool_id":"tooluse_rq7s...","status":"error","error":{"type":"tool_error","message":"Error from tool execute_command: Exit code: 1\n\nStdout:\nOn branch main\nnothing to commit, working tree clean\n\nStderr:..."}}
```

A command that fails is a `tool_result` with `"status":"error"` and `error.type` `tool_error`; the task still ends with `result` `success`. Four commands cost about 0.23 Bobcoins and took about 20 seconds.

## Probe 5: `--max-cost 0.0001`

**What is the error event, and the exit code?** Not observed: no error event was emitted and the exit code was 0. A one-turn task that needs no tool call finished normally, spent 0.044648 against a cap of 0.0001, and ended `success`.

```
{"type":"message","role":"assistant","content":"VERDICT: PAS"}
{"type":"message","role":"assistant","content":"S"}
{"type":"result","status":"success","stats":{"task_id":"6afe5415...","duration_ms":1936,"session_costs":0.044648,"max_cost":0.0001,"tool_calls":0}}
```

Why (from code): `shouldLoop()` starts with `!t || t.stop`, and returns "stop" on the final assistant message before it reaches the cost test. The cost and turn limits are only tested when the task would otherwise take another turn, for example after a tool call. So the cap does not stop a task that finishes in the turn that crosses it, and a task can overspend its cap by one turn. Task 6 must not assume `--max-cost` bounds the spend; it must read `session_costs` from the `result` event.

When the limit is reached on a loop, Bob (from code) emits an `error` event and the final `result` event still says `success`:

```
{"type":"error","timestamp":"...","severity":"error","message":"The task reached the cost limit of <maxCost> (spent: <actualCost>)."}
{"type":"error","timestamp":"...","severity":"error","message":"The task reached the maximum of <maxTurns> turns."}
```

Both messages go through Bob's translation function, so the wording depends on the locale. Classify by event type (`error`), by `session_costs` against the limit and by the turn count, not by the text.

## Probe 6: no key

**Exact stderr?** With `BOB_API_KEY` unset and `HOME` an empty directory (no `--accept-license`), stdout was empty, exit code 1, and stderr was exactly:

```
Error: Bob API key is required. Set BOB_API_KEY environment variable.
```

Bob did not ask for a licence acceptance or any other input in this case.

## Messages that mean Bob is unavailable

From Bob's code, not provoked. These are the descriptions Bob raises (all translated, English shown) and what `unavailablePatterns` matches:

- Key rejected (HTTP 401 with an API key): `Invalid or expired API key.` with title `Request Failed`.
- No credit (HTTP 402): `Budget Exceeded` (`Oh no! It looks like you've gone over your budget allowance of N Bobcoins...`), `Your Free trial has expired`, `Looks like you've put all the trial Bobcoins to good use!...`, `Plan suspended`, `Team Budget Exceeded`.
- A team id is needed (HTTP 402, general key): `No team user is associated with your API key. Please specify a team ID if you are using a general API key.` Not in the patterns: it is a setup error, not an outage.
- Network: `ENOTFOUND`, `ECONNREFUSED`, `ECONNRESET`, `EAI_AGAIN`, `ETIMEDOUT`.

Where Bob prints the rejected-key and no-credit messages in headless mode (stderr or an `error` event) was not observed, so match them in both.

## What Bob 2.1.0 does about nesting and skills

The five facts the factory-inside-Bob feature relies on:

1. Observed — `bob run` refuses to start when `BOB_SESSION` is in the environment, whatever its value, and starts without it. `BOB_SESSION=x env -u BOB_SESSION bob run …` passes the guard and fails on the missing key instead.
2. From code — `--allow-nested` is dead in 2.1.0. It is registered only behind a hardcoded-off dev gate, reachable by no flag, setting or env var.
3. From code — Bob itself deletes `BOB_SESSION` when it re-spawns itself nested, and sets `BOB_SUPERVISED`, which only gates the interactive supervision a headless run never reaches. A headless `bob run` sets `BOB_SESSION` again for the commands it runs, so the strip must happen at every spawn.
4. From code — skills load from `~/.bob/skills/<name>/SKILL.md` in every workspace regardless of trust, interactive and headless. The directory name is the skill name (kebab-case, at most 64 characters) and the frontmatter name is ignored. A workspace skill shadows a global one of the same name. The `description` is the trigger and is truncated at 1024 characters in the listing. An installed skill appears in the next task.
5. From code — a key stored by `/login` stays in Bob's settings store and never reaches the environment of commands a session runs, while a key exported when Bob starts does.
