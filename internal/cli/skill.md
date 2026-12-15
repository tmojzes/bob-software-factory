---
name: factory
description: >
  Use when the user wants to drive the factory: queue a feature for the
  repository, have its spec written, see what the factory is doing, approve
  or reject a spec, publish a job that is ready, start or watch a build,
  rework or drop a job, or open its pull requests.
---

The factory builds features of a repository on its own: `factory` is its
command line. The agents are models on the Bob gateway, which the factory
calls itself. The user is the only one who approves a spec, publishes a ready
job, reviews a pull request, or drops a job. A job either goes on by itself or
gets stuck with a written reason; when it needs the user, say what `factory
show` prints.

## Commands

Run these with the command tool, in the repo the user is in:

    factory add "<feature>"      queue a feature
    factory spec                 have the spec writer write the spec of every queued job
    factory show <id>            read the job's files, spec first
    factory approve <id>...      approve specs
    factory reject <id> "<why>"  have the spec written again, with your reason
    factory run                  work through all approved jobs, oldest first
    factory status               list the jobs, and see which ones need you
    factory publish <id>...      open the PRs of ready jobs
    factory rework <id> ["note"] send a ready, open-PR or stuck job for another pass
    factory drop <id>            give up on a job

To watch the jobs live, replay an agent's steps, or steer a running step at its
next turn, tell the user to run `factory tui` in a terminal. It is interactive,
so it is not for the command tool.

## Rules

- Before `factory approve`, always show the spec — its path, what gets
  built, the open questions — and run approve only when the user said so in
  this conversation. The same for `publish`, rework notes and `drop`.
- A job at `ready` has passed its gates and every reviewer, and waits for
  the user to open its PR. Show the diff summary — the changed files (`git -C
  <job dir>/verify diff --stat <CheckedBase>`; `factory show` prints `<job
  dir>`, and `job.json` there has `CheckedBase`) and the reviews and gates
  that `factory show` prints — then offer `factory publish <id>`, and run it
  only when the user said so in this conversation.
- Start `run`, `spec` and `init` detached, never as one blocking call: a
  foreground command is killed after its timeout, and that kills the
  command's process group mid-step. Use the command tool's background mode,
  which detaches and captures output to files, or `nohup` with stdout and
  stderr redirected to a file. `add`, `show`, `approve`, `publish`, `rework`,
  `status` and `drop` are quick and run in the foreground.
- If a `run` answers "another factory run is active", that is fine: say so.
- When the tool reports that a background command finished, run
  `factory status` once and say what changed — spec-ready (show the spec),
  ready (show the diff summary, and offer `factory publish <id>`), stuck
  (what `show` prints), pr-open (the link `show` prints), done. Also run
  `status` and report whenever the user asks.
- When `run` has ended but `status` still shows `approved` or `rework`,
  start another run the same way.
- `building` for a long stretch is normal: a step can run to its 45-minute
  limit.
- Retry `approve` and `rework` that answer "try again later": the run holds
  that job for at most one step.
- If `init`, `spec`, `run` or `tui` says the key is missing, say that
  `BOB_API_KEY`, the key for the gateway, must be set in the environment.
  `init` needs it too: a model reads the repo to propose the gates.
- Do not edit a spec, `.factory.yml`, or anything under `.factory/` unless
  the user asks for exactly that.
