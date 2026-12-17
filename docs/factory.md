# The factory command line

`factory` takes feature requests for a repo in any language. Its agents
are models on the Bob gateway: the factory calls the gateway's OpenAI-compatible
chat completions API itself, over `openai-go`, and does not run `bob`. The planner
writes a plan for each request, and you approve it. Then a manager works on it
in passes: it splits the work into pieces, workers do the pieces in parallel,
the repo's own gates run, other agents review the result, and the
job waits at `ready` for you to open the pull request. You review the PR and
merge it; in between, a job either goes on by itself or gets stuck with a
written reason. One `run` works on several jobs at once.

[What the Bob gateway API does](./api-probe.md) has the probes behind the
gateway and its profiles.

Read [Limits and risks](#limits-and-risks) before the first run.

## Install

It is made for macOS. You need these on your `PATH`:

- Go 1.26 or later, and `git`. Git must be able to fetch from and push to
  `origin` without asking you anything. If your commits are signed, signing must
  work without asking you anything, too: otherwise the merges that the factory
  makes and the workers' commits wait for you, and fail after a time limit.
- `gh`, logged in to the host of `origin`: `gh auth login --hostname <host>`.
  GitHub Enterprise works.
- Whatever your gates use, for example `task` or `golangci-lint`.

The `bob` CLI is not needed. If one is on your `PATH`, the factory reads its
version once for the `User-Agent` the gateway expects; without one it sends
`bob-shell/2.1.0`.

In a checkout of this repository:

    go install ./cmd/factory

`init`, `plan`, `run` and `tui` need the gateway key in the environment variable
`BOB_API_KEY`. That is the key for the Bob gateway, not one that the `bob` CLI
stores. Do not put it in a repo, a Taskfile or a file that could be committed.
This reads it without showing it or leaving it in your shell history:

    read -rs BOB_API_KEY && export BOB_API_KEY

The factory puts the key itself in the `Authorization` header of its requests
to the gateway. It is not given to the gates, to the commands an agent's
`bash` tool runs, or to `git` and `gh`, and the factory does not store or print
it. Requests go to the public Bob gateway unless `.factory.yml` names another
gateway; see [.factory.yml](#factoryyml) and [api-probe.md](./api-probe.md).

You can also drive the factory from inside a Bob session; see
[Inside Bob](#inside-bob).

## The daily loop

Start `factory` in the repo to work on. Any directory or linked worktree of it
will do.

    factory init                 write a starter .factory.yml, once per repo
    factory init --local         or one of your own, outside the repo
    factory init --model ID      the same, with the manager and worker on model ID
    factory init --profile P     the same, for the gateway profile P (bob or litellm)
    factory add "<feature>"      queue a feature
    factory add --after <id> "<feature>"
                                 queue a feature that is planned once job <id> is merged
    factory plan                 run the gates on the base, then write the plan of every queued job
    factory show <id>            read the job's files, plan and gate table first
    factory approve <id>...      approve plans
    factory reject <id> "<why>"  have the plan written again, with your reason
    factory run                  work through all approved jobs, several at once
    factory tui                  watch the jobs live, and steer the manager
    factory publish <id>...      open the PRs of ready jobs
    factory status               list the jobs, and see which ones need you
    factory rework <id> ["note"] send a ready, open-PR or stuck job for another pass
    factory drop <id>            give up on a job
    factory skill                install the skill that drives all this in Bob

A usual day:

1. `factory add "retry failed downloads"`, for each feature. Put `--` first if the
   text starts with a dash. If a feature builds on the work of a job whose PR is
   not merged yet, use `factory add --after 1 "<feature>"`: see
   [One job, one PR](#one-job-one-pr).
2. `factory plan`. It runs every gate on the base branch first, once per base
   commit, so it takes as long as your gates take. The planner then writes the
   plan. Run `factory show 1`: it prints the path of the plan file, a gate
   table and the plan. Edit the file as you like: `approve` takes it as it is on
   disk. For each gate that is red on the base, the planner proposes `must pass`
   or `not this task: <reason>`. Check each one, above all each `not this task`
   and its reason, and change it if you disagree: the choice is yours when you
   approve. A red gate has no choice only if the base moved after planning, and
   then you write one. A plan with a red gate that has no choice, or with an
   open question that has no answer, cannot be approved.
3. `factory approve 1`, then `factory run`, and do something else.
4. `factory status`. A job whose gates that must pass, and every reviewer, passed
   waits at `ready`. Look at what it changed — the ready gate of `factory tui` shows the
   diff, the gates and the reviews — then `factory publish 1` opens the PR. With
   `auto-publish: true` the run opens it instead. Review the PRs, and merge them
   yourself.
5. If a PR needs work, comment on it and use `factory rework 1`, then
   `factory run`. The manager gets the review threads that are not resolved, the
   reviews, the conversation, the names of failed CI checks, and your note if you
   give one.

### One job, one PR

One task is one job, however large it is, and one job ends in one PR. Do not
split a task into several jobs yourself: the job's manager splits the work into
pieces, and its workers do them in parallel, pass after pass. Add several jobs
only when you want several separate PRs.

A job starts from the base branch, and it sees no other job's work until that
job's PR is merged. A job added with `--after <id>` waits for that: `plan`
leaves it `queued`, says `job N: waits for job M to be merged`, and plans it
once job M is `done`. `plan` first asks `gh` about job M's PR, as `status` does,
so a PR you merged a moment ago counts. `status`, `show` and the tui show such a
job as `queued (after job M)`. `add --after` refuses a job that does not exist,
or that was dropped or closed. If job M is dropped or closed later, the job can
never be planned: `status` says so under NEEDS YOU, and you drop it, or add it
again without `--after`. Only planning waits: a job that is planned already goes
on as before.

`run` ends when there is nothing left that it can work on. It starts with the
oldest job, and works on up to `limits.tasks` jobs at once: see
[Jobs at once](#jobs-at-once). A job at `ready` is like one with an open PR: a
stage for you, not work for `run`. While `run` runs, the other commands can be
used on other jobs, and `run` picks up what you approve or rework. Only one
`run` at a time works on a repo.

`approve`, `rework`, `plan` and `run` fetch the base branch from `origin`.
`plan`, `approve` and `run` run the gates on a base commit only if no job has
run them on it yet. `publish` pushes the job's branch and asks `gh` to open or update the PR.
`status` and `rework` ask `gh` about jobs that have a PR; if that fails, `status`
warns you and still prints the table. `init` asks the gateway; it runs nothing.
`tui` runs the jobs in its own process. The other commands need no network.
Commits are made with your git name, e-mail address and signing settings.

`reject` is for a plan that nothing was built from yet. `drop` removes the job's
checkouts and keeps its other files. It does not touch a branch or PR at `origin`.

## The plan

`plan.md` has ten sections, in this order. The planner writes them, and you can
edit the plan. Each heading must be there exactly once.

1. **Goal**: one or two sentences. It must not be empty.
2. **Out of scope**: what the job must not change. `- none` if nothing.
3. **Gates**: every gate of the config, with its state on the base and the
   choice for it. See below.
4. **Acceptance criteria**: a numbered list of statements that a test or check
   can show to be true.
5. **Proof**: one line for each criterion, in the same order: the test or the
   command that shows it.
6. **Steps**: the steps of the work, in order, as a numbered list. There
   must be at least one.
7. **Unproven cloud behaviour**: what the repo's tests cannot prove, for you to
   confirm. `- none` if nothing.
8. **Gate files**: the files that the gates depend on.
9. **Protected paths**: the protected paths the job must change.
10. **Open questions**: `- Q: question`, with the answer on an indented `A:`
    line. An empty `A:` blocks approval.

Each line of **Gates** is a command in backticks, its state on the base and its
choice, and it has one of four forms:

    - `task build`: green at base, must pass
    - `task lint`: red at base, must pass
    - `task vuln`: red at base, not this task: it fails on main since the last Go update
    - `task test`: red at base, <must pass | not this task: reason>

A gate that is green on the base must pass: a plan cannot say otherwise. A red
gate takes `must pass`, when the job is to turn it green, or `not this task`
with a one-line reason. Such a gate need not turn green, but the job may not make
it worse in the files it changes. Fixing old failures on the way is allowed, not
required. The planner proposes the choice for each red gate, and you review it
before you approve. The fourth line is a red gate with no choice yet: a plan gets
one when the base moves after planning, or the gates change, see
[When the base moves](#when-the-base-moves). You replace the placeholder, and
`approve` refuses the plan while one is left. The
lines are in the order of `gates` in the config, each gate once. A command is
written as a code span, so a backtick, a colon or a comma in it is fine.

**Gate files** protects, and **Protected paths** permits. A gate file is one
that the gates depend on: the task runner file, the linter and test
configuration, a script that a gate runs. Each entry has the syntax of
`protected` in the config. For this job, the files are protected, as if they were
in `protected`. Listing a file under Gate files never lets the job change it: it
may change one only if you also name it under Protected paths, with a reason.
Protected paths are exact paths, or a directory that ends in `/`, one per line as
`- path: reason`. No wildcards, absolute paths or `..`.

The **Steps** are the order of work that the planner intends. The manager and
the workers read them as part of the plan. Nothing checks that they follow them,
and the manager may change them without you: see
[How a job is worked](#how-a-job-is-worked).

`factory show <id>` prints a gate table before the plan: for each gate, its state
on the base commit, the choice for it, and how it did in the newest pass that
ran the gates. Before approval, the choices are the planner's proposal, and a
line under the table says so.

    gate         | at base (3f9a1c20b7de) | choice                                  | last run
    `task build` | green                  | must pass                               | passed
    `task vuln`  | red                    | not this task: it fails on main already | failed

## When the base moves

The states of the gates belong to one base commit. `factory plan` writes them for
the commit it planned on. If the base branch has moved when you approve, or
when the verify step looks at the job, the gates run on the new commit, and
`plan.md` is brought up to them:

- A `not this task` gate that is green on the base now becomes `must pass`,
  by itself.
- A gate that was green and is red now has no choice. The factory does not
  assign one. `plan.md` gets that gate back with its new state and the
  placeholder, and the job goes to `plan-ready` for you to choose. `approve`
  refuses until you have.

The same holds when `gates` in the config changed since the plan was written. A
choice is kept for a gate that was red and still is. A new gate that is green must
pass, and a new one that is red has no choice yet.

`approve` and the verify step both do this. The verify step does it before it runs
the gates of a pass. A gate that needs a choice makes the verify step send the job
to `plan-ready`, and makes `approve` refuse, with the job left where it is. If you
edit `plan.md` while it is being brought up to the base, the factory writes
nothing and keeps your edit. `approve` then asks you to run it again, and the
verify step sends the job to `plan-ready`.

The gates run on a base commit once, however many jobs are planned on it. The runs
are kept in `base-gates/`, see [Where files are](#where-files-are). A gate that
times out or cannot start counts as red. If the gates run again on the same
commit, as after `base-gates/` is deleted, and a gate's state is not the plan's,
`plan.md` is brought up to the new run in the same way.

## Stages

| Stage | What it means | Needs you |
|---|---|---|
| `queued` | waits for its plan; `queued (after job M)` waits for job M to be merged first | drop it or add it again, if job M was dropped or closed |
| `planning` | the gates run on the base, and the plan is written | |
| `plan-ready` | the plan is written, or the base moved and a gate needs a choice | check the choices for red gates, approve plan |
| `approved`, `rework` | waits for `run` | |
| `working` | the manager works on it, in passes; `status` shows `working (pass N, phase)` | |
| `ready` | the gates that must pass and every reviewer passed; the PR waits for you | open the PR |
| `publishing` | it is pushed and the PR is opened | |
| `pr-open` | the PR is open | review PR |
| `stuck` | it cannot go on by itself | read stuck.md |
| `done`, `closed` | the PR was merged, or closed | |
| `dropped` | you gave up on it | |

If you change the plan after you approved it, what the gates and the reviewers
saw stops counting. `run` sends the job back to `plan-ready` before its next step.
`factory publish` does the same if the plan changed while the job was `ready`:
nothing is pushed. A job whose PR is open stays `pr-open` and says `approve plan
(PR outdated)`. Approve the changed plan, and the manager continues on the same
branch. A job that is still `approved`, which no run has started, you can
approve again straight away once its plan has changed.

`status` also finds out what became of the PRs: it sets a job to `done` or
`closed` when its PR was merged or closed, and removes its checkouts. On an open
PR that is not for the current plan, it leaves one comment that says the PR is
outdated and should not be merged.

## How a job is worked

A job at `working` goes through passes. A pass has six phases, in this order,
and `factory status` shows the one the job is in, as `working (pass 2, verify)`.

1. **next**: the manager decides the pass. It is a model on `models.manager`,
   in a step that can read the task repository but not edit files or run
   commands. It is told the plan, what the gates printed in the last verify,
   which gates that must pass are red, what the integrity check and the
   reviewers found, what became of each piece of the last pass and why, and your
   notes. It answers with one JSON object, and the factory reads it: one of
   `pieces`, `replan`, `stuck` or `done`. With `done`, the manager says why the
   work already meets the plan. No worker runs: the pass goes on to verify with
   the work as it is, then to the integrity check and the reviewers, who decide.
   That is for a pass with nothing left to change, as after a rework whose only
   problem was a review that could not be read. A manager that says `done` while
   a gate stays red gets the job stuck for no progress, as any pass would. The
   pieces are the work of this pass, at most
   `limits.workers` of them, each with an instruction and the files or
   directories it is in. With them, the manager may give new Steps. It also
   reports how often each red gate has failed, as the gate's output shows it: a
   count of at least 1 for every red gate, or the reply is not usable.
   The manager reads the output of a failed gate itself and tells the workers
   what failed: a worker sees no gate output.
2. **work**: each piece is done by one worker, a model on `models.worker`, in its
   own clone of the task repository, `workers/<k>/`. At most `limits.workers`
   workers of a job run at a time, and each is held to `limits.step-timeout` and
   `limits.step-turns`. A worker commits its work on its own branch. One that
   commits nothing, leaves files uncommitted, says it is stuck, or fails has its
   piece left out of the merge. The job does not stop for it: the manager's next
   decision is told which piece and why.
3. **merge**: the factory merges the pieces that are done into the task branch
   one after the other, in the order of the pieces. It takes a worker's branch
   with a fetch, and runs no git of its own in a worker's clone. If a piece
   conflicts with the work merged before it, the manager decides whether a new
   piece does it again on the merged work, or drops it. A pass that merged nothing
   is over, and the next one starts.
4. **verify**: the base branch, and what others pushed to the job's branch, are
   merged into the task head in a fresh checkout, `verify/`, and every gate runs
   there. Gates only count from this checkout. The output of each is in
   `passes/<n>/gates/`. The protected-path, gate-file and symlink rules are
   enforced here, and a job that changes a protected path that the plan does not
   name gets stuck. The task branch moves on to what was verified, so that the
   workers of the next pass start from it.
5. **integrity**: a second decision of the manager, in the fresh verify checkout,
   looks at the change for ways around the gates: tests that were skipped,
   deleted or weakened, added lint suppressions, loosened gate or tool
   configuration, swallowed errors, and a new failure, in a file the job changed,
   of a gate that the plan sets aside with `not this task`. Old failures of such
   a gate, and fixes of them, do not count. What it finds is in
   `passes/<n>/integrity.md`. A verdict is of one commit. The manager is asked
   again if the verify of the same pass ends with another commit, and not
   asked again for a commit that it judged already, also after a run was
   stopped. It is a second layer on top of the gates and the
   protected paths, and replaces neither. The reviewers are not given a section on
   the gates that the plan sets aside: that rule is the integrity check's.
6. **review**: the reviewers read the commit that passed, and each gives a
   verdict. A reviewer whose reply is a review without a usable verdict, and
   names a file that the change touches, is not asked to review again: it gets
   its own review back, with what was wrong, and is asked for the verdict on it
   only. If that text was not a complete review, the verdict must be `CHANGES`.
   One whose step failed, or whose reply was empty or names no changed file, is
   asked for the whole review again. Either way it is asked
   at most twice.

If a gate that must pass is red, the integrity check found something, or a
reviewer asks for changes, the job goes on to the next pass, and the manager
decides what is to be done with it. Nothing is published unless every gate that
must pass and every reviewer passed the very commit that is pushed. When they
have, the job moves to `ready`; with `auto-publish: true` it goes on to
`publishing` instead. If the base branch moves before that, the job goes back to
its gates, up to three times. After that it is published as it is, and the PR
says so.

A gate that the plan sets aside with `not this task` runs, and its output is
kept, but it fails no pass.

A gate that was red and turns green on the base while the job is worked on
becomes one that must pass. So does a gate that you add to `gates` in the
config, if it is green on the base: a red one has no choice yet, and sends the
job to you. Either way the job gets its full `limits.stall-passes` for it: the
count of passes without progress starts afresh, since the work that was left
before the gate counted cannot be compared with the work that is left after. No
other change of the base does that.

**Decisions.** Every decision of the manager is a line in `decisions.jsonl`: the
time, the pass, the kind, and the decision as JSON. It is saved before the factory
acts on it. A run that was stopped, or killed, in the middle of a pass goes on
from there: the decisions that are saved are not asked again, the workers that
finished keep their work, which is merged once, and those that did not finish
start over. A reply that is not a usable decision is asked again once, with what
was wrong. A second bad reply gets the job stuck, with the reason, and the run
goes on with other jobs. `factory show` prints the path of `decisions.jsonl` and
the last decision.

**Progress.** The factory keeps the open work after each pass. That is four
things: the set of red must-pass gates, a hash of each one's normalized output,
the manager's failure count for each one, and the number of open findings
(integrity plus reviewer findings). A pass made progress if it beats the best
open work so far: some part went down from the best and no other part went up.
Then it is the new best. Anything else is no progress, and so is a mixed pass.
The code has the last word: a pass whose red set and hashes are the same as the
best so far, and whose findings did not go down, is no progress, whatever the
manager reports. So open work that goes back and forth does not count as
progress every other pass. A pass whose gates did not run keeps the open work of
the pass before it. A hash is of the output without what changes from run to
run, such as timings, temp paths and ports. The first pass whose gates ran has
nothing before it to be compared with: it is the first best. Passes before it,
whose gates did not run, are only counted: one more than `limits.stall-passes` of
them in a row also make the job `stuck`.

After `limits.stall-passes` passes in a row without progress, the job is `stuck`,
and `stuck.md` says so and has what the last verify found, with the manager's
account of it: the failures it counted and the pieces it gave. There is no limit on
the number of passes: a job that makes progress goes on. `approve` and `rework`
start the count again.

**Changing the plan.** The manager may change the plan's Steps by itself, with
the pieces of a pass, or in a replan that changes nothing else. The job goes on
without you. A change to any other section of the plan goes to you: `plan.md`
becomes the manager's plan, the one before is kept as `plan.previous.md`, and the
job waits at `plan-ready`. `factory status` and `factory show` print the manager's
reason. Look at the difference, then `factory approve` it, or edit it first.
Until then nothing of the job runs.

Your notes go to the manager's next decision. A note of `factory rework`, what a
PR says, and a note from the `tui`'s steer line that no decision took (the job
left working, or the run ended first) go to the manager and to the workers it
then starts. They are cleared once the workers of a pass have run: a run that was
stopped before then leaves them for the next one. A steer note that a decision
takes goes to that manager only: it is removed once the decision is saved, and
the workers do not read it.
See [Watching and steering](#watching-and-steering).

## Jobs at once

`run` works on up to `limits.tasks` jobs at once (3 by default). It reads the
limit when it starts: to change it, stop the run and start another. A slot is
for one step of one job. When a step ends, the oldest job that has something to
do gets the slot. A job that you approve while the run is going starts in a free
slot, and does not wait for the steps that are running. A job that gets stuck
frees its slot.

Each job may have up to `limits.workers` workers at once. With the defaults that
is 3 jobs of 4 workers, so up to 12 agents at the same time, and as many
requests to the gateway. That is a load for your machine, for your network and
for the gateway's rate limit. A step that the gateway rate-limits waits and
tries again, within its time limit. If the machine is too small, or the gateway
too slow, lower `limits.tasks` or `limits.workers`.

**The gates of different jobs run at the same time, on one machine.** Each runs
in its own checkout, but nothing else is kept apart. A gate that uses a fixed port, a
database that all jobs share, or a cache or temporary directory with a fixed
name can fail because another job's gate uses it. The factory cannot tell that
from a real failure. For such a repo, set `limits.tasks: 1`, or make the gate
pick its own port or directory, for example from its working directory.

Two jobs that change the same files do not see each other. The second one meets
the first when its PR is merged: then the base has moved, the job is merged with
it in its next verify, and its manager is told of the conflict.

The factory writes to your repository only to fetch the base branch and what
others pushed to a job's branch, to push a job's branch, and to remove what
those left: refs under `refs/factory/` and the temporary worktree of a push. Two
such writes at the same moment would make git refuse the
second one, so a lock keeps them apart, between the jobs of a run and between
factory processes: the second waits for the first. The lock is the file
`owner-repo.lock`, see [Where files are](#where-files-are).

What is not a job's fault halts the whole run, see
[Limits and cost](#limits-and-cost). It stops every job where it is. None of
them is stuck by it, and the next `run` goes on with them. If several steps fail
for such reasons together, the run says the first as its reason, and the others
in the output of `factory run` as "this went wrong, too". The `tui` shows the
first only. Ctrl-C stops all of them in the same way.

## Watching and steering

`factory tui` is the same binary, run in a terminal. It needs `BOB_API_KEY` and
shows the jobs live: their stages and tokens, then the open job's agent turns.
It embeds the engine, so the run it starts is its own. That run works on several
jobs at once, so several jobs can be live in the jobs view. You see the agent
turns of the one job you have open, and a note goes to that job.

In the jobs view, `r` starts a run and `s` stops it, the arrow keys choose a
job, `enter` opens it, `g` opens the ready gate, `m` the memory, and `q` quits.

The job view lists each pass: the manager's decisions, each with its kind and a
one-line summary from `decisions.jsonl`, the workers with their pieces'
instructions and, for the pass that the workers are of, the tokens of each
(`piece: <instruction> (<n> tokens)`), and the reviewers. It replays them from
their JSONL transcripts (`passes/<n>/manager-<kind>.jsonl`, `worker-<k>.jsonl`
and `review-<name>.jsonl`, and `plan-events.jsonl` at the job's top; an
integrity check has one for each commit it judged,
`manager-integrity-<12 characters of the commit>.jsonl`), and shows a
running step's model calls, tool calls and tool results as they happen. While
the job is `working`, the steer line, "note for the manager's next decision", is
open: type a note and press `enter`, and it is queued for the manager's next
`next` decision of that job, the one that starts a pass. It is not given to a step
that is running, and not to the workers that are working. A note is taken only
while the `tui`'s own run (`r`) is going: a job that a headless `factory run`
works on, or one left `working` by a run that was stopped, cannot be steered, and
the `tui` says so. If the job leaves `working`, or the run ends, before a
decision takes the note, the note is kept in the job's notes. Who reads it then
depends on where the job goes on. If it goes on at the work phase, the workers of
the pieces that are not done yet read the note, and it is cleared after that
phase: the manager never sees it. The same holds if a conflict sends a piece back
to a worker. Otherwise the manager reads it when it decides the next pass, and so
do the workers of that pass. The job view and `factory show` list the notes a job
has kept.

The ready gate (`g` on a job at `ready`) shows the diff from the checked base
commit, the gates of the last pass (`passes/<n>/gates/`) with the end of their
output, and every review of every pass with its verdict. `p` publishes, as `factory publish` does, `r`
sends the job back to the manager with a note, and `d` drops it; each asks for a
`y` first. The actions call the `tui`'s own engine, so a publish pushes and opens
the PR while the view keeps going.

The memory view (`m`) shows the memory that every job of the repo shares, under
the state root: `memory/repo.md` in an editor, and the pending suggestions in
`memory/learned.jsonl`. `ctrl+s` saves the editor, `tab` chooses a suggestion,
and `ctrl+p` appends the chosen one to `repo.md` and records that it was
promoted. Every agent of every job is primed from `repo.md` and its own
`agents/<name>/memory.md` and log. The agents' tools do not write `repo.md` or
`learned.jsonl`; the harness does. An agent's `bash` tool can still append to
them through a command, as it can do anything else with your rights: see
[Limits and risks](#limits-and-risks). See [Where files are](#where-files-are).

Quitting the `tui` stops the run it started and leaves every job where it is.

## .factory.yml

It is in the top directory of your repo. `factory init` writes one. It needs
`BOB_API_KEY`: a model, `premium-shell` or the one that `--model` names, reads
your repo and proposes the gates. It looks at the task runner files, the
manifests, the CI workflows and the docs. It reads the files committed at
`HEAD`, in a copy of them: not your working tree, `.git`, or files that are
uncommitted or ignored. It can read files but not edit them or run commands.
Each gate is written under a comment that says where it came from, and the files
that the gates depend on are written as `protected`, each with a comment that
says why. `init` runs none of the gates: they are a proposal, so try each one
before you rely on it. The copy is in a temporary folder that `init` removes. If
it cannot, it still writes the file, and warns you with the folder to delete,
which may hold files of your repo. It never overwrites a `.factory.yml` and
commits nothing.

    # For the factory. It counts once it is on the base branch at origin.
    base: main
    # A job must make each of these pass, unless its plan sets aside a gate that is
    # red on the base. Each runs in a fresh checkout.
    # A model proposed them from reading the repo. None was run.
    gates:
      # from Taskfile.yml, task "build"
      - task build
      # from .github/workflows/ci.yml, job "lint"
      - task lint
    reviewers: [spec, concurrency, security]
    models: { manager: premium-shell, worker: premium-shell }
    limits: { tasks: 3, workers: 4, stall-passes: 3, step-timeout: 45m, step-turns: 200 }
    # A job changes these only if its plan allows it. .factory.yml, .factory/ and .github/workflows/ are always protected.
    # Taskfile.yml: the gates run its tasks
    protected: [Taskfile.yml]

`base` is the branch that the docs or the CI name, if `origin` has it as far
as your repo knows, or else `origin`'s default branch as git knows it, or the
branch you have checked out. `init` says so when it does not use the branch the
model named. `--model` puts its model on `manager` and `worker`; the
reviewers use the manager's. With `--profile litellm`, `init` also writes
`gateway: { profile: litellm }`, and the gateway's URL must be in
`BOB_GATEWAY_URL`.

If the model finds no gate, `init` writes `gates: []` under a comment, says so
and exits 1. If its reply cannot be read, `init` asks once more, and then does
the same. A config without a gate is refused until you add one.

The factory reads the file from `origin`'s base branch, so it counts once it is
committed and pushed there. Your working copy only says which branch is the base.
If it has no `.factory.yml`, the base is `origin`'s default branch as git knows
it, or else the branch you have checked out. Unknown keys are errors.

| Key | Default | Meaning |
|---|---|---|
| `base` | `main` | the branch that jobs start from and PRs go to |
| `gates` | none, at least one is required | shell commands, run in this order; all run, even if one fails. A job must make each pass, except a gate that is red on the base and that its plan sets aside. Each is one line and not empty: put a multi-line command in a script |
| `reviewers` | `[spec, concurrency, security]` | who reviews; at least one |
| `protected` | none | paths a job may not change unless its approved plan names them; this adds to `.factory.yml`, `.factory/` and `.github/workflows/`, which are always protected, and to the plan's Gate files |
| `gateway.profile` | `bob` | `bob` or `litellm`: which gateway, and with it the auth prefix, the path prefix and the fields the gateway rejects |
| `gateway.base` | the `bob` profile's own URL (`https://api.us-east.bob.ibm.com`); for `litellm` none, so `BOB_GATEWAY_URL` is used | the gateway's root URL, without a trailing slash |
| `gateway.user_agent` | the version of the `bob` on your `PATH`, or `bob-shell/2.1.0` | the `User-Agent` header |
| `models.manager` | none, it is required | the model that writes the plan, reads the gates that failed, and makes the manager's decisions: the next pass, the integrity check and the choice about a conflict |
| `models.worker` | none, it is required | the model the workers run on |
| `models.reviewer` | the manager's model | the model every reviewer runs on |
| `auto-publish` | `false` | whether a run opens the PR as soon as the gates and reviewers pass, without stopping at `ready` |
| `limits.tasks` | `3` | how many jobs one `run` works on at once; at least 1; read when the run starts, so a change counts from the next `run` |
| `limits.workers` | `4` | the most pieces of work one pass may split into, and so the most workers a job has at once; at least 1 |
| `limits.stall-passes` | `3` | how many passes in a row without progress make a job stuck; at least 1 |
| `limits.step-timeout` | `45m` | how long each agent step, and each gate, may take |
| `limits.step-turns` | `200` | how many model responses one agent step may take |

`bob` is the public Bob gateway: `apikey` authorization, paths under
`/inference/v1`, and the fields it rejects stripped from requests. `litellm` is
a LiteLLM deployment: `Bearer`, `/v1`, and no stripping. `litellm` has no default
URL, so set `gateway.base` or `BOB_GATEWAY_URL`. [api-probe.md](./api-probe.md)
has the evidence and the models each gateway served. Models are the gateway's
own model ids; `factory init --model` puts one in the manager and the worker.

An entry of `protected` is an exact path, a directory if it ends in `/`, or a
pattern if it has `*`, `?` or `[`. A `*` does not match `/`, and upper and lower
case make no difference. An entry that starts with `**/` is a pattern of a file
name, without `/`, and matches that name in any directory: `**/eslint.config.*`
protects `eslint.config.ts` and `src/eslint.config.js`. Quote it in YAML.
`**` is allowed only there, at the start: anywhere else it is an error.
`.factory.yml`, `.factory/` and `.github/workflows/` are protected in every
repo, and your list adds to them. If your task runner file or linter
configuration has a name that `init` did not list, add it: a job that can change
it can weaken its own gates.

To add a reviewer, write its instructions in `.factory/reviewers/<name>.md`, and
list the name. A name is lower-case letters, digits and dashes, and starts with a
letter. A file named like one of the three built-in reviewers replaces it. These
files, too, count once they are on `origin`'s base branch. Reviewers get tools
that only read: they can read the repo, but not edit it or run commands.

## New repos

A new repo needs a remote named `origin` and one gate that can run. Commit the
repo's files, run `factory init`, then commit `.factory.yml` and push. `init`
reads the committed files, so a repo with no commit is refused. A gate that is
red today is allowed: the repo may not build yet. The plan of each job says, for
each red gate, whether the job must make it pass or leaves it (`not this task`,
with a reason). A job that leaves a gate red may not make it worse in the files
it changes. Setting up the rest can be an ordinary job: its plan names the task runner and linter
configuration it adds under its protected paths, with a reason for each. Update
`gates` afterwards.

## Repos you cannot add files to

If a repo is not yours and its team will not take a `.factory.yml` or
`.factory/reviewers/`, keep the config yourself, outside the repo:

    ~/.config/factory/<repo>/factory.yml
    ~/.config/factory/<repo>/reviewers/<name>.md

If `XDG_CONFIG_HOME` is set to an absolute path, it is
`$XDG_CONFIG_HOME/factory/<repo>/` instead. `<repo>` is the same as in the
directory of the jobs, see [Where files are](#where-files-are).

`factory init --local` writes that `factory.yml`, as `init` writes a
`.factory.yml`: a model proposes the gates in the same way, and it never
overwrites a file. It makes
the directory if there is none, readable only by you. Nothing needs committing.

The file has the keys of a `.factory.yml`, `base` among them. As long as it is
there, it wins: the factory reads nothing of the repo's `.factory.yml` or
`.factory/reviewers/`, on `origin` or in your working copy. A reviewer that is
not built in needs its file in the local `reviewers/`. A command that uses the
file says `using config <path>` once, before the first thing it reports on
standard output. A command that reports nothing does not say it.
`factory show <id>` ends with the config that jobs use now, or with
`config: unknown (<why>)` if that cannot be told. `.factory.yml`, `.factory/` and
`.github/workflows/` stay protected paths in the repo.

An edit counts at once, without a commit. A job whose gates passed with another
version of the file, or of a reviewer file that the file lists, goes back to its gates
before it is reviewed or published. That does not count as a pass. Adding or deleting the
file counts as an edit too.

To go back to the repo's config, have a `.factory.yml` on `origin`'s base branch
and delete the local `factory.yml`. Jobs that were checked with it go back to
their gates.

The agents, and the commands that they and the gates run, can read and write
the local directory like any of your files: the factory does not isolate them,
see [Limits and risks](#limits-and-risks). A job whose code changes the local
config while its gates run gets stuck, and says so: look at the files there
before you use `factory rework`. If it changes them earlier, for example while
a worker works, the factory does not notice, and the job is checked and
reviewed with what it wrote. Any other change, also after the gates or by an
agent of another job, is taken as yours: the job goes back to its gates, and is
checked and reviewed with it.

## Inside Bob

`factory skill` installs a skill that lets a Bob session drive the daily loop
for you. The session runs the commands, shows you the plans and the diff of a
job at `ready`, and waits for your explicit approval before it approves,
publishes or drops anything. It does nothing of that on its own. One request of
yours is one job and one PR: the session does not split it into several jobs,
and uses `--after` when you want a job that builds on another one.

`factory skill` writes `~/.bob/skills/factory/SKILL.md`. It never overwrites
what is there: to update, remove the directory and run `factory skill` again.
Bob loads the skill in its next task, not the one running when you install it.

`init`, `plan`, `run` and `tui` need `BOB_API_KEY`, and that means in the environment
Bob gives the commands a session runs. A key that Bob stores for you with
`/login` stays in Bob's settings and never reaches those commands. Start Bob
with the gateway key exported:

    read -rs BOB_API_KEY && export BOB_API_KEY && bob

A repo that has its own `.bob/skills/factory/` shadows the global skill there:
Bob loads that one instead, whatever it says. It is in the repo, so you see
what it changes in a diff.

The skill starts the long commands — `run`, `plan`, `approve`, `init` — in the
command tool's background mode. `approve` is among them since it may run the
gates on the base. The session watches them on their events and when you
ask, not on a poll loop.

## Stuck and rework

`factory show <id>` prints `stuck.md`: the stage, the reason and what you can do.
`factory rework <id>` starts the count of passes without progress again, and
queues the job. A stuck job goes on from the phase or step that failed. A job at
`ready` starts a new pass, and its manager is told your note; one with an open PR
also gets what the PR says. Where it goes on depends on why:

| Because | Goes on at |
|---|---|
| no usable plan was written, or that ran out of time or turns | a new plan, with `factory plan`, which you approve |
| no progress in `limits.stall-passes` passes in a row | the manager's next decision |
| the manager said it is stuck, or its new steps or plan could not be used | the manager's next decision |
| the manager gave no usable decision twice, or failed or ran out of time or turns | that decision, again: the next one, the integrity check, or the choice about a conflict |
| it changed a protected path | the manager's next decision; or name the path in the plan and approve that |
| a reviewer gave no usable verdict twice, or failed or ran out of time or turns | the reviews of the same commit; those that are done are kept |
| what the reviewers read was changed meanwhile | the reviews |
| the checked commit cannot be taken from the verify directory | the gates |
| the local config changed while the gates ran | the gates, once you have looked at the local config |
| the plan changed while the job was `ready` | `plan-ready`; `factory approve` is next, and nothing was pushed |
| the commit to publish could not be proven, even after its gates ran again | the gates |
| the push or the PR failed | publishing, if the branch is unchanged, else the gates |

The manager reads notes when it decides a pass, so with a note a job that is stuck
after the work phase starts a new pass. One that is stuck at the work phase goes
on with its workers, who read the note.
If it got stuck at its plan, the note goes to who writes that. You can also edit
the approved plan of a stuck job and `approve` it again.

A worker that fails does not make the job stuck. Its piece is not merged, and the
manager is told why. The job is stuck only when the manager cannot go on, or after
`limits.stall-passes` passes without progress.

## Limits and cost

Nothing stops on tokens. The factory counts them, as the gateway reports them on
every response: prompt and completion tokens, cache hits included. `COST` in the
status table and `TOKENS` in the `tui` are what the job has used in total: a
request that failed before it reported usage is not in it. The tokens of each
worker are counted on their own: `factory show` prints, under `workers of pass
<n>:`, each piece's state, tokens and instruction, and the `tui` shows the
tokens beside the piece in the job view. `step-turns` bounds how many model
responses a step may take, `step-timeout` bounds its wall clock,
and `limits.stall-passes` how many passes may go by without progress. The two
limits on a step hold for the manager's decisions and the workers alike. A worker
that was stopped starts afresh the next time, with its piece: what it did in its
clone is not kept.

The gateway's Bobcoin budgets do not see this traffic. Bobcoins were the
gateway's task-system accounting, which raw chat completions bypass; what the
factory spends is not counted in any Bobcoin budget, and whether it is metered
for billing upstream is not visible from outside. [api-probe.md](./api-probe.md)
has the evidence. Watch the tokens in `factory status` or in `factory tui`; the
factory will not stop at any amount of them.

If the gateway rejects the key, has no credit, or cannot be reached, the request
fails. A step is tried once more. What is not a job's fault halts the whole run
and leaves every job as it was: no key or credit, no network, a `gh` login that
has expired, a push or PR that fails on this machine and not at `origin` or
GitHub, as on a full disk. The run also halts when two jobs in a row got stuck
because the gateway failed, since that may not be because of them. "In a row"
means the order in which their steps end, and jobs that run at once end in any
order.

| Exit code | Meaning |
|---|---|
| 0 | success; that a job got stuck is no error of `run` or `plan` |
| 1 | error, or you stopped the command |
| 2 | wrong arguments |
| 3 | `init`, `plan`, `run` or `tui` without `BOB_API_KEY`, or a command that halted; one line says what to fix |

## Where files are

A job is in `~/.local/state/factory/<repo>/<id>/`, or, if `XDG_STATE_HOME` is set,
in `$XDG_STATE_HOME/factory/<repo>/<id>/`. `<repo>` comes from the URL of `origin`.
Nothing of a job is written into your working tree, index or branches. The job's
directory has:

- `job.json`, `plan.md`, earlier plans that you rejected, `plan-events.jsonl`,
  and `stuck.md`
- `plan.previous.md`: the plan as it was before the manager changed it, when the
  change was sent to you. `plan.md.next` is there only while a change of the
  Steps is being put in place.
- `decisions.jsonl`: every decision of the manager, one line each, saved before
  it was acted on
- `task/`: the job's task repository, which holds the task branch. Only the
  factory writes it.
- `workers/<k>/`: the clone of the worker of piece `k`, made with
  `git clone --shared` from `task/`. The factory takes a worker's branch with a
  fetch and runs no git of its own in the clone. The clone is removed once its
  piece is merged, failed, dropped or done again by another piece. If it cannot be
  removed, the run warns and goes on: the next pass sets what is left aside,
  next to it, and makes a fresh clone. The warning is in the output of
  `factory run`; the `tui` does not show it.
- `passes/<n>/`: what pass `n` did. What each worker said (`worker-<k>.md`), the
  output of the gates (`gates/`), `findings.md` when the verify found something
  (a red gate, for one), `integrity.md` when the integrity check found something,
  `reviews.json` when a reviewer wants changes, each reviewer's review, and the
  steps' transcripts (`manager-next.jsonl`,
  `manager-conflict-<k>.jsonl`, `worker-<k>.jsonl`, `review-<name>.jsonl`), and
  `manager-integrity-<first 12 characters of the commit>.jsonl` for each commit
  that the integrity check judged
- `agents/<name>/`: the agent's `memory.md` and the harness's `log.md`
- `verify/`, where the factory checks the work in a fresh checkout

The memory that every job of the repo shares is under the repo's state
directory, beside the job directories: `memory/repo.md` and
`memory/learned.jsonl`. So is `owner-repo.lock`, the lock that keeps two writes
to your repository apart, see [Jobs at once](#jobs-at-once). It is an empty
file that stays; do not delete it while a factory command works.

The runs of the gates on the base are there too, in `base-gates/`: one directory
for each base commit and gate list, with each gate's output and result. Jobs
share them, so the gates run once for a base commit. Nothing removes them, so
the directory only grows. A gate that is red because of the environment, such as
a timeout under load or no network, stays red for that base commit, and plans on
it get that state. Deleting `base-gates/` is safe: the gates run again the next
time they are needed, and a run of an old commit starts afresh. A plan whose
states are not those of the new run is brought up to it, so a gate that was red
only because of the environment, and is green now, must pass. Do it when no
`plan`, `approve` or `run` is working on the repo.

`task/`, `workers/`, `verify/` and `stuck.md` are removed once the PR is merged or closed, or
the job is dropped, and so is what your repo keeps of the job's branch under
`refs/factory/`. The rest is kept.

## Limits and risks

**There is no isolation.** The agents run unattended, as you, with your files,
your network and your logins. Their file tools stay inside the step's checkout,
symlinks included: a link that leads outside it is refused. They also refuse a
protected path unless the approved plan names it. But their `bash` tool runs any
command with your rights, and is not held to the checkout. A worker that writes
outside its clone through a command is not stopped. Protected paths, the fresh
checkout and the reviewers guard what is published. They do not guard your
machine, or any system that you can reach.

**The `base-gates/` cache is trusted state.** A job's plan and its approval rely
on what is in it: which gates are red on the base. A gate, or a worker's
`bash`, can write into it like into any of your files, since there is no
isolation, and then plans would take a wrong state as the base's. The factory
does not check the files in it. If you think that a gate or an agent has written
there, delete `base-gates/`.

**Gates run with your permissions, too.** They are commands of your repo, and
they run code that an agent wrote. Committed code or a gate that reads or writes
outside its checkout is not stopped either: that is in the diff, which the
reviewers and you read.

**A gate that runs a script the job can edit** runs what the job wrote. `npm run
lint` and a `make` target are such scripts: a job can change the file that says
what they do. Prefer a direct tool command, or add the file to `protected`.
The same holds for code that dependencies run when they are installed: a job can
add dependencies, and the reviewers and you see that in the diff.

**Gates start in a fresh checkout** of the job's commit with the base branch
merged in, and what others pushed to the job's branch. It has no ignored and no
generated files, so gates must fetch and generate what they need. They must not
change tracked files, commit or switch branches: that fails the verify.

**Symbolic links** that a job adds or changes must be relative, stay inside the
repo and have no `..` in them. Otherwise the verify fails.

**Submodules:** work that is only inside a submodule is not part of the job. Only
the commit that the repo records counts, so a submodule whose recorded commit was
not updated is checked at the old one. The fresh checkout does not fetch
submodules: a gate that needs one has to do that itself.

**Git hooks:** the clones are made without your git template, so your hooks and
excludes are not in them. Your own `pre-push` hook does run when the factory
pushes, in a temporary worktree.

**Never merged, never forced:** the factory does not merge PRs, and it does not
force-push. If someone else pushes to a job's branch, for example with GitHub's
"Update branch" or a fixup commit, the factory merges that in as it merges the
base branch, and checks and reviews the result like the rest: a protected path
that it changes, or a conflict, counts as the job's. A push that finds such a
commit at `origin` sends the job back to its gates first. Publishing gets stuck if
`origin` has a push URL that is another repository than its fetch URL.

**CI:** the factory does not wait for it. If it fails, use `rework`.

**Stopping:** a `run` that you stop with Ctrl-C, or by closing its terminal, ends
what it started and leaves its job where it is. If it is killed, an agent step, a
gate or a push it started may run on, the step within its turn and time limits,
until the next `run` ends them, or `drop`, or `status` when it finds the job's PR
merged or closed. The next `run` continues the job. A `tui` that you quit stops
the run it started the same way.
