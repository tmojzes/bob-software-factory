---
name: factory
description: >
  Use when the user wants to drive the factory: queue a feature for the
  repository, have its spec written, see what the factory is doing, approve
  or reject a spec, start or watch a build, rework or drop a job, or open
  its pull requests.
---

The factory builds features of a repository on its own: `factory` is its
command line. The user is the only one who approves a spec, reviews a pull
request, or drops a job. A job either goes on by itself or gets stuck with a
written reason; when it needs the user, say what `factory show` prints.

## Commands

Run these with the command tool, in the repo the user is in:

    factory add "<feature>"      queue a feature
    factory spec                 have Bob write the spec of every queued job
    factory show <id>            read the job's files, spec first
    factory approve <id>...      approve specs
    factory reject <id> "<why>"  have the spec written again, with your reason
    factory run                  work through all approved jobs, oldest first
    factory status               list the jobs, and see which ones need you
    factory rework <id> ["note"] send a stuck job or an open PR for another pass
    factory drop <id>            give up on a job

## Rules

- Before `factory approve`, always show the spec — its path, what gets
  built, the open questions — and run approve only when the user said so in
  this conversation. The same for rework notes and `drop`.
- Start `run`, `spec` and `init` detached, never as one blocking call: a
  foreground command is killed after its timeout, and that kills the
  command's process group mid-step. Use the command tool's background mode,
  which detaches and captures output to files, or `nohup` with stdout and
  stderr redirected to a file. `add`, `show`, `approve`, `rework`, `status`
  and `drop` are quick and run in the foreground.
- If a `run` answers "another factory run is active", that is fine: say so.
- When the tool reports that a background command finished, run
  `factory status` once and say what changed — spec-ready (show the spec),
  stuck (what `show` prints), pr-open (the link), done. Also run `status`
  and report whenever the user asks.
- When `run` has ended but `status` still shows `approved` or `rework`,
  start another run the same way.
- `building` for a long stretch is normal: a step can run to its 45-minute
  limit.
- Retry `approve` and `rework` that answer "try again later": the run holds
  that job for at most one step.
- If `spec` or `run` says the key is missing, say that Bob must be started
  with `BOB_API_KEY` exported.
- Do not edit a spec, `.factory.yml`, or anything under `.factory/` unless
  the user asks for exactly that.
