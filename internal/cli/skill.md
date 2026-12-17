---
name: factory
description: >
  Use when the user wants to drive the factory: queue a feature for the
  repository, have its plan written, see what the factory is doing, approve
  or reject a plan, publish a job that is ready, start or watch a build,
  rework or drop a job, or open its pull requests.
---

The factory builds features of a repository on its own: `factory` is its
command line. The agents are models on the Bob gateway, which the factory
calls itself. The user is the only one who approves a plan, publishes a ready
job, reviews a pull request, or drops a job. A job either goes on by itself or
gets stuck with a written reason; when it needs the user, say what `factory
show` prints.

## Commands

Run these with the command tool, in the repo the user is in:

    factory add "<feature>"      queue a feature
    factory add --after <id> "<feature>"
                                 queue a feature that waits until job <id> is merged
    factory plan                 run the gates on the base, then write the plan of every queued job
    factory show <id>            read the job's files, plan and gate table first
    factory approve <id>...      approve plans
    factory reject <id> "<why>"  have the plan written again, with your reason
    factory run                  work through all approved jobs, several at once
    factory status               list the jobs, and see which ones need you
    factory publish <id>...      open the PRs of ready jobs
    factory rework <id> ["note"] send a ready, open-PR or stuck job for another pass
    factory drop <id>            give up on a job

To watch the jobs live, replay an agent's steps, or steer a working job by a
note for the manager's next decision, tell the user to run `factory tui` in a
terminal. It is interactive, so it is not for the command tool.

A manager runs each approved job in passes: it decides the pieces of a pass,
workers do them in parallel, then the gates, an integrity check and the reviewers
look at the result. `factory status` shows `working (pass N, phase)` and, after a
pass, the gates that must pass and are still red. `factory show` prints the path
of `decisions.jsonl` and the manager's last decision.

`factory run` works on up to `limits.tasks` jobs at once (3 by default), the
oldest first, so `factory status` can show several jobs as `working`. That is
normal. If the gates of a repo cannot run side by side, because they share a port
or a database, `limits.tasks: 1` in the config makes the run work on a single
job. Suggest it to the user; do not edit the config yourself.

## Rules

- One request of the user is one job: one `factory add`, with the user's
  words, however large the request is. Never split a request into several jobs.
  The job's manager splits the work into pieces, and its workers do them in
  parallel. One job ends in one PR.
- Add several jobs only when the user asks for several separate PRs.
- A job starts from the base branch, and it sees no other job's work until
  that job's PR is merged. So when the user wants a job that builds on another
  job's work, use `factory add --after <id> "<feature>"`: it waits until job
  `<id>` is merged.
- Before `factory approve`, always show the plan — its path, what gets
  built, the gate table that `factory show` prints, the choice for each red
  gate, and the open questions — and run approve only when the user said so in
  this conversation. The same for `publish`, rework notes and `drop`.
- The planner proposes a choice for each gate that is red on the base: `must
  pass`, or `not this task: <reason>`. The choice is the user's. Before asking
  for approval, show every red gate with its proposed choice, above all each
  `not this task` with its reason, and ask whether to keep or change it. Change
  a choice in the plan only when the user said so.
- If the base moved after planning, `approve` or a run can hand a job back at
  `plan-ready` with a red gate that has no choice. Show that gate and what
  changed, and ask the user which choice to write. `approve` refuses a plan
  that has a red gate without one.
- A job at `ready` has passed the gates that must pass and every reviewer, and
  waits for the user to open its PR. Show the diff summary — the changed files (`git -C
  <job dir>/verify diff --stat <CheckedBase>`; `factory show` prints `<job
  dir>`, and `job.json` there has `CheckedBase`) and the reviews and gates
  that `factory show` prints — then offer `factory publish <id>`, and run it
  only when the user said so in this conversation.
- `plan` first runs every gate on the base branch, which takes as long as the
  gates take. `approve` may run them too, if the base has moved since the plan
  was written, and nothing tells beforehand whether it will.
- Start `run`, `plan`, `approve` and `init` detached, never as one blocking
  call: a foreground command is killed after its timeout, and that kills the
  command's process group mid-step. Use the command tool's background mode,
  which detaches and captures output to files, or `nohup` with stdout and
  stderr redirected to a file. `add`, `show`, `publish`, `rework`, `status` and
  `drop` are quick and run in the foreground.
- If a `run` answers "another factory run is active", that is fine: say so.
- When the tool reports that a background command finished, run
  `factory status` once and say what changed — plan-ready (show the plan and
  the gate table), ready (show the diff summary, and offer `factory publish <id>`), stuck
  (what `show` prints), pr-open (the link `show` prints), done. Also run
  `status` and report whenever the user asks.
- A background `approve` that fails prints why, such as a red gate without a
  choice: show that to the user.
- When `run` has ended but `status` still shows `approved` or `rework`,
  start another run the same way.
- `working` for a long stretch is normal: a job goes through many passes, and a
  step can run to its 45-minute limit. A pass makes progress only if it beats
  the best open work so far. A job that makes no progress for
  `limits.stall-passes` passes in a row (3 by default) gets stuck, with "no
  progress" as its reason.
- If the manager changed the plan, other than its steps, the job waits at
  `plan-ready`, and `status` and `show` print the manager's reason. Show the user
  what changed — the plan, and `plan.previous.md` beside it — and approve only
  when they say so.
- Retry `approve` and `rework` that answer "try again later": the run holds
  that job for at most one step.
- If `init`, `plan`, `run` or `tui` says the key is missing, say that
  `BOB_API_KEY`, the key for the gateway, must be set in the environment.
  `init` needs it too: a model reads the repo to propose the gates.
- Do not edit a plan, `.factory.yml`, or anything under `.factory/` unless
  the user asks for exactly that. A choice for a red gate is such an edit.
