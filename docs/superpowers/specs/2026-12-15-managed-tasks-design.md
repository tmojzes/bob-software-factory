# Managed tasks for any repo: design

Date: 2026-12-15. Status: implemented, plans 1 to 4.

## Intent

The owner wants to point `factory` at any repository, in any stack, and use
it for two kinds of work that today's design handles badly or not at all:

- **New features**, which today's flow handles well: spec, approve, build,
  check, review, ready.
- **Fixes where the gates are already red**: a security finding, a
  regression, failing tests, lint debt. Here the owner wants to name the red
  gates and have the factory keep working until they pass.

Three parts of today's design get in the way:

1. **`language:` is required** (`go` or `javascript`). It picks the built-in
   reviewers, the default protected paths, and the checks `init` suggests.
   None of that needs a language, and it keeps the factory out of every other
   repo. The owner considers the requirement wrong and accepts breaking
   changes to remove it.
2. **Gates must pass to be configured.** `factory init` comments out a check
   that fails, and errors when none pass. During `run`, any failing check
   sends the job back to the builder, and after `limits.rounds` (default 2) the
   job is stuck. A gate that is red on the base therefore can't be set at all,
   and if it could, it would fall on every job.
3. **One fixed pipeline, one job at a time.** Code runs spec, build, check,
   review in a fixed order, and `factory run` works through one job at a
   time, oldest first. Nothing plans the work, splits it, or adapts the steps
   to what is still failing.

The owner's model: **each task has its own manager**, which manages the
workers (implementation, testing, review). The manager decides how to split
the work and which steps reach the goal, and makes sure no worker got around
the gates. Tasks run in parallel, and so do the workers within a task.

## Decisions the owner made

- `language:` is removed. Breaking changes are fine.
- A gate can be red when it is configured. Nothing needs to pass at `init`.
- One kind of task, not separate feature and fix types. A feature and a fix
  differ only in their goal and in which gates must be green at the end (see
  [Gates in a task](#gates-in-a-task)).
- Every task, feature or fix, has a **plan that the owner approves** before
  any worker starts.
- Each task has a **manager**. It decides the split, the steps and the
  replanning, and checks the work for ways around the gates.
- Tasks run in **parallel**. Within a task, **workers run in parallel, each in
  its own git checkout**: a clone per worker that shares objects with the
  task's repository (`git clone --shared`), not a `git worktree`. The owner
  chose this over worktrees because worktrees share config and hooks, which
  would let a worker's settings run inside the factory's own git calls (see
  [Worker clones](#worker-clones)).
- **No token budgets.** `limits.step-tokens` and `limits.job-tokens` are
  removed, and nothing stops on tokens.
- `factory init` has **a model propose the gates** by reading the repo.
- A red gate the plan marks `not this task` may stay red, but the task may
  not make it **worse in the files it touches**.
- **Approach B** (below): Go code drives the manager's cycle, and the
  manager model makes the decisions at each point in it.

## Goals

- `factory` works on a repo in any language, with no language setting.
- A task can make red gates green, and keeps going while it makes progress.
- A red gate on the base never silently becomes the job of an unrelated task.
- Several tasks progress at once. A wide fix (lint across many packages) is
  split across parallel workers.
- What is published still passed every gate it was meant to pass, in a fresh
  checkout, and its reviewers. An agent saying so is not enough.

## Non-goals

- Isolation or sandboxing of agents. That stays as described in
  "Limits and risks" of `docs/factory.md`.
- Merging PRs, or waiting for CI. Unchanged.
- Migrating old config files or old jobs in place (see
  [Breaking changes](#breaking-changes)).
- Counting failures inside a gate's output in code for each tool. Code sees
  exit codes and output. Interpreting the output is the manager's job.

## Anti-goals

The design has failed, even if everything runs, if any of these happen:

- A task is reported green when a gate it must pass did not pass in a fresh
  checkout of the published commit.
- A worker gets a gate to pass by weakening it (skipping or deleting tests,
  suppressing lint, changing gate configuration or commands, catching and
  ignoring errors), and the task still reaches `ready`.
- A red base gate becomes a task's job to fix without the approved plan
  assigning it, or a task makes an unassigned red gate worse in the files it
  changes, and still reaches `ready`.
- A task grinds on indefinitely with no progress.
- Anything is written into the owner's working tree, index, branches or
  worktree list.

## Approaches considered

**A. The manager is an agent with tools.** One long agent step with tools
such as `plan`, `start_worker`, `merge_worker`, `run_gates`, `ask_reviewer`,
`ask_owner`. It is the most flexible, and it can invent moves. Resuming after
a crash means replaying a long transcript. Tests need scripted whole
conversations. Its choices are harder to audit, and the flow depends on the
model calling the right tools in the right order.

**B. Code drives the cycle, and the manager model decides (chosen).** Go code
runs a fixed cycle (plan, approve, split, workers, merge, verify, integrity
check, review, replan). At each decision point it calls the manager model,
which returns a structured answer that the code validates and saves. The model
makes every decision the owner listed: the split, the steps, whether a diff
gets around a gate, and when to replan or give up. Each saved decision is a
point to resume from. It fits the existing engine, job store, fake gateway
tests and `tui` replay. It can't invent a move that isn't in the cycle.

**C. Rewrite from scratch (dropped).** The git safety, fresh-checkout
verification, protected paths, publish flow and `tui` are hardened and reused
as they are. Breaking the config does not require discarding them.

The owner chose B because it gives the manager every decision they described
while no AI controls the flow itself, so no step can be skipped.

## The design

### Config

`.factory.yml` (and the local `factory.yml`) becomes:

    base: main
    gates:
      - task build
      - task test
      - task lint
    reviewers: [spec, concurrency, security]
    protected: [Taskfile.yml]
    gateway: { profile: bob }
    models: { manager: premium-shell, worker: premium-shell, reviewer: premium-shell }
    auto-publish: false
    limits: { tasks: 3, workers: 4, stall-passes: 3, step-timeout: 45m, step-turns: 200 }

| Key | Default | Meaning |
|---|---|---|
| `base` | `main` | unchanged |
| `gates` | none; at least one is required | shell commands; a gate is green when it exits 0. May be red today |
| `reviewers` | `[spec, concurrency, security]` | unchanged, but the built-ins are stack-neutral |
| `protected` | `[]` | extra protected paths, **added to** the always-protected list and to the plan's list (see [Protected paths](#protected-paths)) |
| `gateway.*` | unchanged | unchanged |
| `models.manager` | required | the manager's model; also plans, and proposes gates for `init` |
| `models.worker` | required | the model every worker runs on |
| `models.reviewer` | `models.manager` | every reviewer's model |
| `auto-publish` | `false` | unchanged |
| `limits.tasks` | `3` | how many tasks one `run` works on at once *(my call)* |
| `limits.workers` | `4` | how many workers one task runs at once *(my call)* |
| `limits.stall-passes` | `3` | passes in a row without progress before a task is stuck *(my call)* |
| `limits.step-timeout` | `45m` | unchanged: one agent step, and one gate run |
| `limits.step-turns` | `200` | unchanged |

Removed, and refused with a message saying what replaced each one:
`language`, `checks` (→ `gates`), `models.builder` (→ `models.worker`),
`models.spec-writer` and `models.tester` (the manager does both),
`limits.rounds` (→ `limits.stall-passes`), `limits.step-tokens`,
`limits.job-tokens`, `step-cost`, `job-cost`. Unknown keys stay errors.

*My call:* the spec-writer and tester roles merge into the manager. Writing
the plan is the manager's first decision. Explaining failed gate output to a
worker is part of the manager writing that worker's next instructions.

### `factory init`

`init` runs one read-only agent step on `models.manager` (from `--model` or
the default). It reads the repo: task runners (Taskfile, Makefile, justfile),
manifests (`package.json`, `pyproject.toml`, `Cargo.toml`, `go.mod` and
others), CI workflows, the README and contributing docs. It returns the gates
it proposes. `init` writes them to the config, one comment line above each
saying where the gate came from (for example `# from .github/workflows/ci.yml,
job "lint"`). It also writes the base it detects, and protected entries for
the gate configuration files it found (Taskfile, linter and test runner
configs).

- `init` does **not** run the gates. It needs `BOB_API_KEY`.
- It never overwrites a config and commits nothing (unchanged), and
  `--local` works as today.
- The agent must not propose gates that run a script the repo defines when a
  direct command exists (today's reason: a task can change `package.json`
  scripts). Prompt guidance, not a code rule, because there is no generic way
  to tell in code. *(My call.)*
- If it finds nothing, it writes a commented template and says so, and the
  command exits non-zero, as today when no check passes.

### The task and its plan

`factory add "<goal>"` queues a task, as `add` does today. The goal can be a
feature ("retry failed downloads") or a fix ("make task lint and task test
pass", "fix CVE-… in the upload handler").

`factory plan` (replacing `factory spec`) has the manager write the plan of
every queued task. **Before planning, code runs every configured gate on the
current base in a fresh checkout and records which are red, with their
output.** The manager gets that, the goal, and read access to the repo.

The plan replaces today's spec. It keeps the spec's sections and parsing rules
(Goal, Out of scope, Acceptance criteria, Proof, Unproven cloud behaviour,
Protected paths, Open questions) and adds two:

- **Gates**: every configured gate, each with its state at the base (`green`
  or `red`) and one of:
  - `must pass`: required green at the end. Every gate that is green at the
    base is `must pass`. A plan may not mark one otherwise. Code enforces
    this.
  - `not this task`: allowed only for a gate that is red at the base, with a
    one-line reason. It need not turn green, but the task may not make it
    worse where it touches the code (the owner's decision): see step 5 of
    [the cycle](#the-managers-cycle). Fixing old failures along the way is
    allowed, not required.
- **Steps**: the manager's intended steps, as a numbered list, and how it
  expects to split them across workers.

Code checks that the Gates section lists exactly the configured gates, with
states that match what was recorded at the base, and that every red gate is
assigned.

**When the base moves** *(my call)*: the recorded states belong to one base
commit. Approval and every Verify compare that with the current base. If it
moved, code runs the gates on the new base (cached per base commit, so
parallel tasks share the run). Then:

- a `not this task` gate that is now green on the base becomes `must pass`
  automatically (every gate green at the base is `must pass`), and the task
  goes on;
- a gate that was green and is now red on the base, broken by someone else,
  sends the task back to `plan-ready` with the new gate table. The owner
  decides whether this task fixes it or marks it `not this task`, as at the
  first approval. Nothing is assigned silently. A plan for a fix has red gates as `must pass`. A plan for a feature
in a repo with red lint says either `must pass` (fix it too) or `not this
task`. **The owner decides that when approving.**

`factory show`, `approve` and `reject` work on the plan as they do on the spec
today: open questions block approval, and editing an approved plan makes
everything downstream stop counting.

**Replanning without approval.** The manager may change **Steps** freely
during the task. A change to Goal, Out of scope, Acceptance criteria, Proof,
Gates or Protected paths sends the task to `plan-ready` for the owner's
approval, with the previous plan kept for comparison. Code detects this by
hashing each section. *(My call: it keeps "the owner approves what gets done"
while letting the manager adapt how.)*

### The manager's cycle

Each task runs this cycle once approved. Each **decision** is a call to the
manager model that returns structured output (a JSON object with a fixed
schema per decision). Code validates it, and saves it to
`decisions.jsonl` in the task folder before acting on it. A malformed answer
is asked again once, with the parse error, as the spec writer is today.

1. **Split** *(decision)*. From the plan, the last verification's gate output
   and any findings, the manager returns a list of **pieces** to run now. Each
   piece has a worker instruction and the files or area it expects to touch.
   At most `limits.workers`.
2. **Work.** Each piece gets a worker: an agent step on `models.worker` with
   today's builder tools, run in its own clone (see
   [Worker clones](#worker-clones)) on its own branch, started from the task branch's
   current head. Workers run in parallel and must commit their work. A worker
   may run the gates itself with its `bash` tool. That's for its own use and
   counts for nothing.
3. **Merge.** As each worker finishes, code merges its branch into the task
   branch. On a conflict, code aborts that merge and records it. The manager
   *(decision)* chooses to redo that piece on top of the merged head, or to
   drop it for this pass.
4. **Verify.** Code checks the merged task head exactly as today's check
   step does: a fresh checkout with the base merged in, protected paths
   checked against the plan, no tracked files changed by the gates, links
   checked. Then every gate runs. The results are recorded for every gate,
   `not this task` gates included (for information).
5. **Integrity check** *(decision)*. The manager reads the diff from the base
   and the gate results, and answers whether any change gets around a gate:
   skipped, deleted or weakened tests, added lint suppressions, changed gate
   or tool configuration, errors swallowed so a check passes. This is the
   check of a gate that went from red to green. A finding goes back as a
   piece for the next pass, with the finding as its instruction.
   The same decision covers each `not this task` gate: the manager compares
   its output in this Verify with its output at the base, and flags every
   failure that is new and in a file the task's diff changes. Each one is an
   integrity finding. Code supplies both outputs and the list of changed
   files. Judging which failures are new is the manager's, since code can't
   parse an unknown tool's output. This is the
   second layer. The first, in code, is that gates only count from the fresh
   checkout, and protected paths stay locked.
6. **If any `must pass` gate is red, or the integrity check has findings:**
   the manager *(decision)* reports progress (see [Progress](#progress-and-stopping))
   and returns the next pieces, possibly with changed Steps, or says it is
   stuck with a reason. Back to 2.
7. **If every `must pass` gate is green and the integrity check is clean:**
   the reviewers run on the merged head, as today: parallel, read-only, with
   verdicts. Their findings go to the manager, which turns them into pieces.
   Back to 2. When every reviewer passes, the task moves to `ready` (or to
   `publishing` with `auto-publish`). From there everything is as today:
   publish, the base moving, PR comments, `rework`.

**Steering:** a note from the `tui` for a task goes to the manager at its next
decision, and through it to the workers. *(My call: today's per-step steering
of a running worker can stay as well.)*

**Rework:** `factory rework <id> ["note"]` gives the manager the note, PR
threads and CI failures (as the builder gets them today), and the cycle
restarts at Split. A replan that touches the approved sections goes back to
approval, as above.

### Progress and stopping

There's no token limit. A task stops when it stops making progress.
*(All of this section is my call.)*

After each pass, code records the pass's **open work**:

- the set of red `must pass` gates, and a hash of each one's normalized
  output (timestamps, durations and temp paths removed, as far as is
  practical);
- for each red `must pass` gate, the number of failures the manager reads
  from its output (reported at step 6). Every red gate must have a count of
  at least 1: a decision that leaves one out is not usable;
- the number of open findings: integrity findings plus reviewer findings
  (CHANGES verdicts, counted per finding). Reviewers only run once the gates
  are green, so in a pass that never reached review, that part is the
  integrity findings alone.

A pass **made progress** if it beats the **best open work so far**: some
part of its open work went down from the best and no other part went up. The
first best is the open work after the first pass whose gates ran since the
owner last sent the task on (`approve` or `rework`), and a pass that made progress becomes the
new best. The order is: red gates first, then failure counts, then findings.
Everything else, including a mixed pass (one gate green, another newly red),
counts as **no progress**. A pass whose red set and output hashes match the
best so far, and whose findings did not go down, made no progress whatever
the manager reports, so the manager can't talk itself into continuing. Since
a pass is held to the best and not to the pass before it, open work that
goes back and forth (a cheat the integrity check finds, then its undoing)
does not count as progress every other pass. This bounds every loop the old
`limits.rounds` bounded, the reviewer and integrity loops included: a feature
whose reviewers keep finding as much as before stalls out just like a red
gate that doesn't move. A pass whose gates did not run carries the open work
of the pass before it. If there is none yet, the pass has no open work and is
only counted, and one more than `limits.stall-passes` of them in a row are a
stall too.
- After `limits.stall-passes` passes in a row without progress, the task is
  `stuck` with the last gate output and the manager's account of it.
- The manager may also declare itself stuck at step 6.
- Per step, `step-timeout` and `step-turns` still apply, so a single worker
  stuck in a loop is ended.

Tokens are still counted and shown (`status`, `tui`, per task and per
worker), but nothing acts on them.

### Worker clones

The rule from `internal/engine/engine.go` holds: once an agent controls a
repository, the factory runs none of its own git commands in it, so hooks,
`core.fsmonitor`, filter and merge drivers an agent wrote never run inside a
factory git call.

- **The task repository** (`<task>/task/`, trusted): made and written only
  by the factory. It holds the task branch. Merges of worker branches happen
  here.
- **Worker clones** (`<task>/workers/<n>/`, untrusted): made by the factory
  with `git clone --shared` from the task repository, at the task head, on
  branch `worker/<n>`. Objects aren't copied, so starting a worker is cheap.
  After it is made, the factory runs no git in it.
- **Taking a worker's work:** the task repository fetches `worker/<n>` from
  the worker clone, the way `Checkout.FetchJob` takes the builder's branch
  from today's job clone. Uncommitted work is found by looking at files, as
  today.
- Worker clones are removed after their branch is merged or dropped. The
  fresh verify checkout stays separate, as today. The owner's own repository,
  working tree, branches and worktree list are never touched.

### Parallel tasks

`factory run` keeps its per-repo lock (one `run` per repo) and runs up to
`limits.tasks` tasks at once, each in its own goroutine with its own manager.
Tasks are picked oldest first, as now. A stuck task frees its slot.
Two tasks that change the same files conflict only when the base moves under
one of them. Today's "base moved, back to verify" handling covers it, and the
merge conflict becomes a piece for that task's manager.

Halting conditions that are not a task's fault (no key or credit, no network,
expired `gh` login, local disk failure) still halt the whole run, and every
running task stops where it is.

### Protected paths

- **Always protected** (code, any repo): `.factory.yml`, `.factory/`,
  `.github/workflows/`, and the files of other CI systems that `init` finds
  are listed in `protected` by `init`. *(My call: workflows join the fixed
  list because they define what CI enforces in every stack.)*
- **The config's `protected`** adds to that.
- **The plan's "Gate files" section** (new): the manager lists the files the
  gates depend on (task runner files, linter, test and build configuration,
  the scripts a gate runs), as exact paths, directories ending in `/`, or
  today's patterns. Those become protected for this task. The owner sees them
  at approval. Today's Go and JavaScript default lists go away. The plan's
  prompt uses them as examples of what to list.
- **The plan's "Protected paths" section keeps today's meaning**: the
  protected paths, from any of the lists above, that this task is *allowed*
  to change, each as `- path: reason`, exact paths or directories only. It
  permits and never protects. *(My call: two sections, so naming a gate file
  can't also unlock it.)*

Code enforcement is today's: a worker's file tools refuse protected paths,
and Verify fails a pass whose diff touches one the plan doesn't name.

### Reviewers

One built-in set, written for any stack: `spec` (today's text is already
nearly stack-neutral), `security` and `concurrency`, rewritten without Go or
Node specifics. They are still overridable by `.factory/reviewers/<name>.md`.
Reviewers stay read-only and run only once the `must pass` gates are green.

### Stages

Proposed set (exact names left to the builder):
`queued`, `planning`, `plan-ready`, `approved`, `working` (the cycle, with
the current pass and phase shown in `status` and the `tui`), `ready`,
`publishing`, `pr-open`, `rework`, `stuck`, `done`, `closed`, `dropped`.

### Commands

Unchanged except: `spec` → `plan`. `init` loses `--language` and needs
`BOB_API_KEY`. `show` prints the plan, the gate table (base state, last
state) and the decisions log path. `status` shows the pass number and the red
`must pass` gates. The `tui` job view shows the manager's decisions and each
worker's steps, live and replayed. The `factory skill` text (`internal/cli/skill.md`)
is updated to match.

### Breaking changes

- An old config is refused with one message listing what to change. No
  automatic migration.
- Jobs in the state folder from the previous version were to be listed by
  `status` as `legacy`, with `show` and `drop` working on them and every other
  command refusing them. *(My call: the job model changes too much to continue
  them.)* The listing was not built, because nobody had jobs of the old
  version.
- `docs/factory.md`, the README's factory section, and the skill are
  rewritten for the new model.

## Left to the builder

- Package structure: how the cycle sits next to or replaces
  `internal/engine`'s steps, and what the manager's decision schemas look
  like in Go.
- Prompt wording for the manager's decisions, the workers, `init`'s gate
  proposal, and the stack-neutral reviewers.
- Exact stage names, worker branch names, file layout inside the task folder.
- How output is normalized for the progress hash.
- How the `tui` lays out a task with several workers.
- Test strategy, using the existing fake gateway and fake binaries.
