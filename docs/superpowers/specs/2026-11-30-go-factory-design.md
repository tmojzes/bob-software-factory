# Go factory: design

Status: awaiting approval. Items marked **(call)** were proposed by Claude and
shown to the owner without objection, or settled by Claude while writing. All
other decisions are the owner's.

## Intent

The owner builds Go backends for their company and wants Bob to carry the work
without being babysat. They approve a spec, walk away, and come back to a pull
request. It must be reusable across their Go repos.

The existing factory in this repo is a prompt that makes a Bob session
orchestrate other Bobs. The thing enforcing the rules is then itself an agent,
so someone has to watch it. It also does not match Bob Shell 2.1.0 (read from
its code, not run): `model:` in an agent file is rejected and the error is
swallowed (`modelTier` is expected), `tools:` is ignored (`groups` is read), and
no `SendMessage` agent tool was found.

## Goals

- Two human touches per job: approve the spec, review the PR.
- No question to the human between those touches. A job finishes or becomes
  `stuck` with a written reason; other jobs continue.
- Ordinary code, not an agent, decides what happens next. No PR is opened
  unless every check passed on the exact commit being proposed.
- One installed program, working in any Go repo, new or existing. **(call)**
- The PR carries its evidence: spec, check results, reviewer verdicts, cost.

## Non-goals

- Merging. The factory never merges.
- Languages other than Go.
- The fake IBM Cloud. It is the second project, designed separately, and can be
  the factory's first real job. Here it is only another check.
- Running against real cloud accounts. The owner does that before merging.
- An HTML dashboard, parallel jobs, Linux or CI hosting. **(call)**
- Changing the existing website, `prompt.md`, or `factory/` files. **(call)**

## Anti-goals

- It needs watching, or stops mid-job to ask.
- A green PR whose checks were skipped, weakened, or misreported.
- Anything specific to one repo compiled into the program.
- Company specs or job files landing in this public repo.

## Constraints

- Bob Shell 2.1.0 or later; Go; macOS. `bob run` needs `BOB_API_KEY`, so `factory`
  reads it from its environment and passes it to Bob. It never stores, prints or
  logs it. `spec` and `run` stop at once with a clear message when it is unset.
- PRs go to a GitHub Enterprise host through the owner's existing `gh` login.
- Expect no CI in target repos. The factory's checks may be the only gate.
- This repo's remote is public.
- **No isolation.** The owner chose this after seeing a macOS sandbox and Apple
  `container` as alternatives, knowing that headless Bob approves its own
  commands and can reach what their account can reach, including shared company
  systems. Each job has its own checkout and Bob runs with
  `--command-security`. Build no other containment.

## Approaches

Who runs the loop:

1. Fix the prompt. Smallest, but the orchestrator is an agent: it can skip or
   misreport checks, and builder resume only works within one Bob task.
2. Prompt plus a check script. Pass or fail is honest, but Bob still decides
   when to run it.
3. **Picked:** a small Go program that runs `bob run` per step. More code to
   own, but checks cannot be skipped, state survives crashes, and limits apply
   per step.

How changes are proven: mocks only (shared wrong assumptions pass), **fake cloud
(picked)**, or a real sandbox (slow, costs money, needs a live key).

Where the human returns: **spec approval and PR (picked)**, PR only (a wrong
spec gets built unnoticed), or auto-merge (nobody reads `main`).

Isolation: **none (picked)**, macOS sandbox, or Apple `container`.

## How it behaves

### Flow

    add -> queued -> spec -> spec-ready -> [owner approves] -> approved
        -> building -> checking -> reviewing -> pr-open -> [owner merges] -> done

Any active stage can become `stuck`. The owner can also `reject` a spec.

### Commands

    factory init                 write a starter .factory.yml for this repo
    factory add "<feature>"      queue a feature
    factory spec                 write specs for every queued job
    factory show <id>            print the job's files, spec first
    factory approve <id>...      approve specs
    factory reject <id> "<why>"  back to queued; next `spec` run uses the reason
    factory run                  work through approved jobs, oldest first
    factory rework <id> ["note"] queue a pr-open or stuck job for another pass
    factory status               table of jobs; also settles merged/closed PRs
    factory drop <id>            abandon a job and delete its checkout

`init`, `show` and `drop` are calls, as is that `approve` uses the spec file
as it is on disk, so the owner edits it directly before approving.

    ID  FEATURE                       STAGE       ROUND  COST  NEEDS YOU
    7   retry attach script download  pr-open     2      4.10  review PR
    8   pagination for hosts          spec-ready  -      0.30  approve spec
    9   cluster name validation       reviewing   1      1.90
    10  parallel VSI delete           stuck       2      6.20  read stuck.md

### Spec

Contains: the goal, what is out of scope, numbered acceptance criteria, how each
criterion will be proven (named test or check), and open questions. A job with
unanswered open questions cannot be approved; the owner answers them in the file.
A spec also names any `protected` path the job must change, and why.

`approve` records the spec's hash. **(call)** The hash is checked before every
step: if the file changed, the job returns to `spec-ready`, earlier checks and
reviews stop counting, and an open PR is marked as outdated. After re-approval
the builder resumes the same branch with the new spec. This is also how the owner
fixes a wrong spec on a stuck job: edit the file, then `approve`.

### Build

The builder works on branch `factory/<id>-<slug>` in the job's own clone, commits
its work, and may use its own judgement only inside the spec. If the spec is
wrong or impossible it writes `STUCK: <reason>` as the first line of its final
message and stops. The first build uses a new Bob task; later rounds resume it.

### Checks

The program runs the repo's configured checks itself, in order, in a fresh
checkout it makes of the job's commit with current base merged in, and saves each
command, exit code, duration and output. All run even when one fails, so the
builder sees everything. **(call)**

The fresh checkout (`verify/`) is remade at every check step and belongs to the
program. Changed files, protected paths and the diff reviewers see are computed
there. The clone is only the builder's workspace: nothing in it (git settings,
hooks, attributes, index, objects, ignored or embedded files) can produce a pass.
Checks therefore start without ignored files and fetch their own dependencies.
This is verification, not isolation: a builder that writes outside its clone, or
committed code that reads outside the checkout, is out of scope. The owner
approved this change on 2026-11-30.

- Config is read from the base branch, never from the job branch.
- A diff against base that touches a `protected` path not named in the approved
  spec makes the job stuck. Named paths are allowed, and the PR lists their diff
  first. To allow another, the owner adds it to the spec and approves again;
  there is no override flag. **(call)**
- The checks come from base, but a check such as `task test` runs the branch's
  Taskfile. That is why Taskfiles are protected.
- An empty check list is an error: `run` refuses. **(call)**
- A symlink the job adds or changes that leads outside the repo fails the round.
- Before checks, the program merges current base into the job's commit in the
  fresh checkout. A conflict goes back to the builder and uses a round. Config is re-read from base at that
  point, so "passed" always refers to the merged commit. **(call)**
- A dirty tree after the builder finishes is a failed check. **(call)**
- Any new commit invalidates earlier check results and reviews.

### Review

Reviewers run in parallel after checks pass. Built in: `spec` (criteria and test
quality, including mocks that only confirm the code's own assumptions),
`concurrency` (goroutines, context, timeouts, polling), and `security` (secrets,
input, dependencies). A repo adds its own as `.factory/reviewers/<name>.md`, for
example resource safety: ownership, partial failure, state, never deleting what
it does not own. A repo file with a built-in's name replaces it. **(call)**

Each reviewer gets the spec, the diff, the check results and read access to the
fresh checkout. It runs with `--disable-tool-groups
edit,execute,mcp,browser,subagent,subtask,mode`. Its final message must begin
`VERDICT: PASS` or `VERDICT: CHANGES`; the program saves it. Anything else is
retried once, then the job is stuck. All reviewers finish before the builder
resumes, with every finding in one file.

One round is one builder pass plus its checks and, if they pass, its reviews.
Failed checks and `CHANGES` both use a round. `limits.rounds` counts rounds after
the first, default 2. Exceeding it makes the job stuck. `rework` gives a fresh allowance of
rounds and of `job-cost`; `status` always shows the job's total. **(call)**

### PR and rework

When everything passes, the program pushes exactly the checked commit from the
fresh checkout to `origin`, with the owner's hooks on, and opens a PR with `gh`. It
remembers what it pushed and builds later versions on it, so it never has to force. The body holds the spec, a check table,
verdicts, rounds and cost. If CI exists and fails, the owner uses `rework`; the
program does not wait for CI. **(call, changed from the earlier sketch, since the
example repo has no CI and waiting would keep `run` busy)**

`rework` only queues: it marks the job and records its inputs, and `run` does the
work. `rework` on an open PR collects unresolved review comments, the PR conversation,
failed CI job names and the optional note, resumes the builder, and repeats
checks and reviews before pushing to the same branch. It never force-pushes;
base changes are merged in. **(call)**

### Stuck

`stuck.md` states the stage, the reason, and what the owner can do. Causes:
rounds exhausted, builder `STUCK`, protected path, cost or turn limit, step
timeout, unusable verdict, or a failure specific to the job after one retry.

`rework` re-enters at the step that failed, not always the builder: **(call)**

| Stuck because | Re-enters at |
|---|---|
| spec step failed | spec, still needing approval |
| rounds, builder `STUCK`, build timeout, build cost | builder |
| unusable verdict or review limit | reviews, same commit |
| push or PR creation failed | PR, if the commit is unchanged |
| protected path | edit the spec and `approve`, or builder with a note to undo it |

Failures that are not the job's fault (missing or rejected Bob key, expired GitHub login,
no credit, no network) halt the whole run and leave every job as it was. **(call)**

### Crash and resume

State is written before and after every step. On start, `run` finds an
interrupted step and repeats it from its beginning: checks and reviews are simply
rerun, a build is resumed. A lock prevents two runs in one repo, but only the job
being worked on is locked: `add`, `approve`, `reject`, `rework`, `status` and
`drop` work on other jobs meanwhile. `run` picks up newly approved or reworked
jobs and exits when none are left. `spec` may run alongside it. **(call)**

## Per-repo config

`.factory.yml` in the target repo (YAML, because `*.hcl` is gitignored in the
example repo):

    base: main
    checks: [task build, task test, task lint, task vuln]
    reviewers: [spec, concurrency, security, resource-safety]
    limits: { rounds: 2, step-timeout: 45m, step-cost: 5, step-turns: 200, job-cost: 20 }
    protected: [.factory.yml, .factory/, Taskfile.yml, .golangci.yml]

Cost figures are Bob's units and are calls to tune after the first real jobs.
With no Taskfile, `init` suggests `go build ./...`, `go test -race ./...`,
`go vet ./...`. It tries each command once and reports which pass today; a failing
one is written commented out, for the owner to decide. **(call)**

New repos: the owner creates the repo with a `go.mod`, one compiling package, a
`.factory.yml` from `factory init`, and a first commit. Scaffolding a service is
then an ordinary job whose spec names the Taskfile and config it adds, so its
first checks are the plain `go` ones. The owner updates `checks` afterwards, or
lets the spec name `.factory.yml`. **(call)**

## Where things live

- Program: this repo, `cmd/factory` and `internal/`. Nothing company-specific. **(call)**
- Jobs: `~/.local/state/factory/<repo-id>/<job-id>/` with `job.json`, `spec.md`,
  `rounds/<n>/` (checks, reviews, Bob event log) and `stuck.md`. Never in a repo.
- Clones and fresh checkouts: in the job folder, without a remote, so only the
  program pushes. They are removed after merge, close or drop; job files are kept.
  **(call)**

## Bob facts to build on

Read from Bob 2.1.0's code; confirm before relying on them.

- `bob run` auto-approves by default. Use `--format stream-json`, `--trust`,
  `--max-cost`, `--max-turns`, `--command-security`.
- `--resume <task-id>` requires the same workspace path the task was made in.
- Reaching the cost limit emits an `error` event but a later `result` event still
  says `success`. Read the event stream; do not trust the last event or exit code.
- Bob refuses to start inside another Bob session, so run `factory` from a
  normal shell.

## First step: prove the unproven

Before other work, with the owner's go-ahead since it spends Bob credit, run tiny
tasks in a toy repo and confirm: how to get the task id, resume from a separate
process, reviewer tool limits actually hold, cost reporting, and that
`--command-security` lets `go`, `task` and `git commit` through. If resume fails,
start a fresh builder each round with the spec, diff and findings. If cost cannot
be read, turn and time limits stand in. If reviewers can still edit or execute,
or `--command-security` blocks normal Go work, come back to the owner.

## Testing

Unit tests for the state machine and a fake `bob` and `gh` on `PATH` covering:
pass first time, changes then pass, rounds exhausted, malformed verdict, cost
limit, timeout, protected path, crash at every stage, rework. Race detector on.
No test calls real Bob.

## Done when

One real feature in a real Go repo goes from `add` to a PR the owner would merge,
with no input between approval and review. Until the fake cloud exists, proof is
the repo's own checks and tests, and the spec states any cloud behaviour left
unproven so the PR shows it; the fake itself may be this first job. A deliberately broken check, a
weakened Taskfile and a killed run each behave as described.

## Left to the builder

Package layout, libraries, prompt wording, state format, log rendering, table
layout, spec template wording, slug and repo-id rules.
