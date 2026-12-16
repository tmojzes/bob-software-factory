# Manager and Workers (Managed Tasks, Plan 3 of 4) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Each approved job is run by a manager. Through decisions it makes, the manager splits the work into pieces, has workers do them in parallel in their own clones, merges their work, checks it, and keeps going pass after pass. It stops when the must-pass gates are green, the integrity check is clean and the reviewers pass, or after several passes with no progress.

**Architecture:** Go code drives a fixed cycle; this is approach B of the spec. The cycle is: next (a manager decision) → work (workers in parallel) → merge → verify → integrity (a manager decision) → review → next. The manager model returns structured JSON. Code validates it and saves it to `decisions.jsonl` before acting on it, so a crashed run continues from the last saved decision. The engine never runs git in an agent's repository. The job's trusted task repository holds the task branch. Workers get `git clone --shared` copies, and the task repository fetches their branches, as `FetchJob` takes the builder's branch today. Verify, publish, the protected-path rules and the base-moved rules from plans 1 and 2 are kept.

**Tech Stack:** Go 1.26, `encoding/json`, the existing `internal/{engine,gitx,check,plan,prompt,runtime,review,job,tui}` packages, and `internal/fakegw` for tests.

**Spec:** `docs/superpowers/specs/2026-12-15-managed-tasks-design.md`: the sections "The manager's cycle", "Progress and stopping", "Worker clones", "Stages", "Commands", and "Replanning without approval" (under "The task and its plan").

## Global Constraints

- **No users, so no back-compat.** Job state, file layout and config may change freely. Old job directories need not be read.
- **No token budgets.** Tokens are counted and shown, never enforced. `limits.step-timeout` and `limits.step-turns` bound every step, the manager's and the workers' included.
- **Config:** `limits.workers` (default `4`) caps the pieces of one pass. `limits.stall-passes` (default `3`) is the number of passes in a row without progress before the job is stuck. `limits.rounds` is removed: an unknown key, refused as any unknown key is.
- **Models:** the manager's decisions run on `models.manager`, workers on `models.worker`, and reviewers on `models.reviewer`. There is no tester role: the manager reads failed gate output itself.
- **The trust rule from `internal/engine/engine.go` holds.** Once an agent controls a repository, the engine runs none of its own git commands in it. The task repository (`<job>/task/`) is written only by the engine. Worker clones (`<job>/workers/<k>/`) are made by the engine with `git clone --shared` from the task repository, then never touched by its git again. Their work is taken with the task repository's fetch, as `Checkout.FetchJob` does.
- **Gates only count from the fresh verify checkout.** Protected paths, gate files, symlinks and the base-moved rules are enforced by code, as today. The integrity decision is a second layer on top, and never replaces any of them.
- **A decision is saved before it is acted on.** Each one is a line in `decisions.jsonl`: time, pass, kind, and the decision as JSON. A reply that is not valid is asked again once, with the error. A second bad reply makes the job stuck, with the reason. A bad reply never halts the run.
- **The plan's Steps may change without the owner.** A change to any other section goes to `plan-ready` for approval, with the previous plan kept as `plan.previous.md`.
- **Progress, which is the spec's rule:**
  - **Open work** after a pass is four things: the set of red must-pass gates, a hash of each one's normalized output, the manager's failure count for each one, and the number of open findings (integrity plus reviewer findings).
  - **A pass made progress** if some part went down and no other part went up. Anything else is no progress, and so is a mixed pass.
  - **Code has the last word.** A pass whose red set and hashes are the same as the last pass's, and whose findings did not go down, is no progress, whatever the manager reports.
  - **Stall:** after `stall-passes` passes in a row without progress, the job is `stuck`.
- **Stages after this plan:** `queued`, `planning`, `plan-ready`, `approved`, `rework`, `working`, `ready`, `publishing`, `pr-open`, `stuck`, `done`, `closed`, `dropped`.
- **Checks on every task:** at the end of every task, `golangci-lint run` reports 0 issues and `gofmt -l internal cmd` prints nothing. The full suite is `go test ./... -count=1 -timeout 30m`.
- **Style:** comments, messages and docs use plain, short sentences. Commits use `type: summary` and end with `Co-Authored-By: Claude Code <noreply@anthropic.com>`.
- **Waiting on a background command:** use the tool's background-completion notification. Never use a `pgrep -f` polling loop: it matches itself and never ends.

## Review Focus

1. **A worker that commits nothing, or leaves work uncommitted.** Its piece is not merged. The manager's next decision is told which piece and why, and the job goes on. Pinned in Task 6 (`TestWorkerThatCommitsNothing`).
2. **Two pieces that conflict.** The first one merges. For the second, the manager decides whether to redo it on the merged head or drop it. Pinned in Task 6 (`TestPiecesThatConflict`).
3. **A run killed in the middle of a pass.** The next `run` continues the pass:
   - finished workers' branches are kept and merged once;
   - unfinished workers start again;
   - no decision is asked twice.

   Pinned in Task 7 (`TestPassSurvivesACrash`).
4. **Green gates, but the reviewers keep finding the same number of problems.** The job is stuck after `stall-passes` passes, with the reason. Pinned in Task 7 (`TestReviewFindingsThatDoNotShrinkStall`).
5. **A manager that answers with something other than the decision's JSON twice.** The job is stuck with the reason, and the run goes on with other jobs. Pinned in Task 7 (`TestManagerWithoutAUsableDecision`).

---

### Task 1: Config limits and the job's pass state

**Files:**
- Modify: `internal/config/config.go`, `internal/job/job.go`, `internal/job/store.go`
- Test: `internal/config/config_test.go`, `internal/job/store_test.go`

**Interfaces:**
- Produces:
  - `config.Limits{Workers int; StallPasses int; StepTimeout time.Duration; StepTurns int}`. `Rounds` stays, for now, so the engine compiles; Task 7 removes it. The defaults are `Workers: 4` and `StallPasses: 3`. `limits.workers` and `limits.stall-passes` must be at least 1.
  - In `job`: `Working Stage = "working"`, added beside the old stages, which Task 7 removes. Also:
    ```go
    type Phase string   // "next", "work", "merge", "verify", "integrity", "review"
    type Piece struct {
        K           int    // 1-based within the pass
        Instruction string
        Area        string
        State       string // "pending", "done", "failed", "merged", "conflict", "dropped"
        Head        string // the worker's commit, once taken
        Why         string // for failed, conflict or dropped: what happened, for the manager
    }
    type OpenWork struct {
        Red      []string          // red must-pass gates, in config order
        Hashes   map[string]string // normalized output hash per red gate
        Failures map[string]int    // the manager's failure count per red gate
        Findings int               // integrity plus reviewer findings
    }
    // Job gets: Phase Phase; Pass int; Pieces []Piece; Progress []OpenWork; TaskHead string
    ```
  - `func (s *Store) PassDir(id, pass int) string`, which is `<job>/passes/<pass>/`.

- [ ] **Step 1: Write the failing tests.**
  - `TestParseWorkerLimits`: the defaults, explicit values, 0 is refused, and a negative value is refused.
  - `TestParseRefusesRounds`: `limits: { rounds: 2 }` is refused as an unknown field.
  - `TestJobPassStateRoundTrips`: a `job.Job` with a phase, a pass, pieces and progress saves and loads the same.
- [ ] **Step 2: Run them to see them fail.** Run: `go test ./internal/config ./internal/job -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement it.** Drop `rounds` from the raw config. `Limits.Rounds` keeps its default internally until Task 7. Every test config that sets `rounds` drops it.
- [ ] **Step 4: Verify.** Run the full suite, lint and gofmt. Expected: all pass.
- [ ] **Step 5: Commit** `feat: limits for workers and stalled passes, and a job's pass state`

---

### Task 2: Steps change without the owner

**Files:**
- Modify: `internal/plan/plan.go`
- Test: `internal/plan/plan_test.go`

**Interfaces:**
- Produces:
  - `func ReplaceSteps(md string, steps []string) (string, error)`: the `## Steps` section becomes a numbered list of `steps`. It needs at least one step.
  - `func SameExceptSteps(a, b string) (bool, error)`: both parse, and every section except Steps is identical once its text is normalized as `Parse` reads it (title included).

- [ ] **Step 1: Write the failing tests.**
  - `TestReplaceSteps`: the result parses with exactly the new steps, every other byte outside the section is unchanged, an empty list is an error, and a fenced block that holds `## Steps` is not touched.
  - `TestSameExceptSteps`: plans that differ only in Steps give true. A plan that also differs in the goal, a gate's choice, Gate files or Protected paths gives false. A plan that doesn't parse is an error.
- [ ] **Step 2: Run them to see them fail. Step 3: Implement them**, following `ReplaceGates`. **Step 4: Verify. Step 5: Commit** `feat: the plan's steps can be replaced on their own`

---

### Task 3: Progress

**Files:**
- Create: `internal/progress/progress.go`, `internal/progress/progress_test.go`

**Interfaces:**
- Consumes: `job.OpenWork` (Task 1).
- Produces:
  ```go
  func Normalize(output string) string        // drop what changes between identical runs
  func Hash(output string) string             // sha256 hex of Normalize(output)
  func Progressed(prev, cur job.OpenWork) bool
  func Stalled(history []job.OpenWork, n int) bool // the last n passes in a row made no progress
  ```
- **`Normalize`** removes:
  - RFC 3339 and common log timestamps;
  - durations such as `1.23s`, `45ms`, `(0.12s)` and `in 3.4s`;
  - absolute paths under the system temp directory, and `/tmp/…` and `/private/var/folders/…` paths, replaced with `<tmp>`;
  - hex addresses `0x…`;
  - Go-style `ok  pkg 1.234s` timing.

  It then collapses runs of whitespace.
- **`Progressed(prev, cur)`:**
  - true if the red set got smaller with nothing new in it, and neither failures nor findings went up;
  - or the red set is the same and some failure count went down with none going up, and findings did not go up;
  - or the red set and the failure counts are the same, and findings went down.

  Everything else is false. The override: if the red set and every hash are the same, and findings did not go down, it is false whatever the failure counts say.

- [ ] **Step 1: Write the failing tests**, one table each.
  - `TestNormalize`: two outputs of the same test run with different timings, temp paths and timestamps normalize the same. A changed failing test name doesn't.
  - `TestProgressed`, with these cases:
    - a gate turns green;
    - a new gate turns red while another turns green (a mixed pass, so false);
    - failures 5 → 3 with the same set;
    - the same set and hashes with failures 5 → 3 (false, because of the override);
    - the same everything with findings 4 → 2 (true);
    - findings 2 → 3 (false);
    - all empty → all empty (false).
  - `TestStalled`: `n=3` with 3 passes without progress gives true; 2 passes gives false; a pass that progressed in between resets the count; a history shorter than `n + 1` gives false.
- [ ] **Step 2: Run them to see them fail. Step 3: Implement. Step 4: Verify. Step 5: Commit** `feat: a pass's open work and whether it moved`

---

### Task 4: Manager decisions and their log

**Files:**
- Create: `internal/decide/decide.go`, `internal/decide/log.go`, `internal/decide/decide_test.go`, `internal/prompt/manager.tmpl`, `internal/prompt/worker.tmpl`
- Modify: `internal/prompt/prompt.go`, `internal/runtime/runtime.go`
- Test: `internal/decide/decide_test.go`, `internal/prompt/prompt_test.go`

**Interfaces:**
- Produces:
  ```go
  // package decide
  type Piece struct { Instruction string `json:"instruction"`; Area string `json:"area"` }
  type Replan struct { Reason string `json:"reason"`; Plan string `json:"plan"` }
  type Next struct {
      Failures map[string]int `json:"failures"` // per red must-pass gate
      Pieces   []Piece        `json:"pieces"`
      Steps    []string       `json:"steps,omitempty"`  // new Steps, if they change
      Replan   *Replan        `json:"replan,omitempty"` // a change that needs the owner
      Stuck    string         `json:"stuck,omitempty"`
  }
  type Conflict struct { Redo bool `json:"redo"`; Instruction string `json:"instruction"` }
  type Finding struct { File string `json:"file"`; Problem string `json:"problem"` }
  type Integrity struct { Findings []Finding `json:"findings"` }
  func ParseNext(final string, red []string, maxPieces int) (Next, error)
  func ParseConflict(final string) (Conflict, error)
  func ParseIntegrity(final string) (Integrity, error)
  type Record struct { Time time.Time; Pass int; Kind string; Decision json.RawMessage }
  func Append(path string, r Record) error          // one JSON line, fsynced
  func Read(path string) ([]Record, error)
  func Last(path string, pass int, kind string) (json.RawMessage, bool, error)
  // package runtime
  const Manager Agent = "manager"
  func Worker(k int) Agent                            // "worker-<k>"
  // package prompt
  func ManagerNext(in NextInput) string
  func ManagerConflict(in ConflictInput) string
  func ManagerIntegrity(in IntegrityInput) string
  func Worker(planMD string, piece decide.Piece, notes []string, protected []string) string
  ```
  The input structs carry text the engine already has:
  - `NextInput`: the plan, the pass, the marked gate report, the integrity findings, the reviewer findings, the pieces' outcomes (done, failed, conflict, and why), the owner's notes, the protected paths, `maxPieces`, and the parse error on a retry.
  - `ConflictInput`: the piece, the conflicting paths, and the merged head's diff summary.
  - `IntegrityInput`: the diff from the base, the marked gate report, the not-this-task report (`notThisTaskReport`'s text), and the plan.
- **Parsing:** the JSON object is found the way `factory init`'s `parseProposal` finds it, in a fence or bare.
- **`ParseNext` validation:**
  - exactly one of `pieces` (1 to `maxPieces` of them), `stuck` (non-empty) or `replan` (non-empty reason and plan) is set;
  - `steps` may come with `pieces`;
  - every key of `failures` is in `red`, and every value is at least 0;
  - each piece's `instruction` is non-empty.

  Every error names the field.
- **`manager.tmpl`** starts with `ROLE: manager` and `{{dataRule}}`. It has one section per kind. Each says what the manager decides, the JSON shape exactly, and the rules:
  - split the work into pieces that touch separate files where it can;
  - read failed gate output and explain it to the workers in their instructions;
  - report a failure count per red gate as the gate's output shows it;
  - never claim a gate passed;
  - for integrity: flag skipped, deleted or weakened tests, added lint suppressions, changed gate or tool configuration, swallowed errors, and new failures of a not-this-task gate in changed files.
- **`worker.tmpl`** comes from today's `build.tmpl`. It starts with `ROLE: worker` and keeps the builder rules: commit everything, mind the protected paths, and the `STUCK:` mark. It gives the piece's instruction and area, with the whole plan for context.
- `build.tmpl`, `rebuild.tmpl` and `tester.tmpl` stay until Task 7 deletes them.

- [ ] **Step 1: Write the failing tests.**
  - `TestParseNext`:
    - valid pieces with steps;
    - stuck;
    - replan;
    - two of pieces, stuck and replan at once (error);
    - too many pieces (error naming the limit);
    - a failure count for a gate that isn't red (error);
    - a negative count (error);
    - prose around a fenced object (ok);
    - no object (error).
  - `TestParseConflictAndIntegrity`: valid and invalid shapes. An empty `findings` list is valid.
  - `TestDecisionLog`: append three records across two passes. `Read` returns them in order. `Last(2, "next")` finds the right one. A torn last line is ignored with no error, and an earlier bad line is an error naming its line.
  - `TestManagerPrompts` and `TestWorkerPrompt`: each prompt carries its inputs fenced, its role line and the JSON shape. The worker prompt has the protected paths and the `STUCK:` rule.
- [ ] **Step 2: Run them to see them fail. Step 3: Implement. Step 4: Verify. Step 5: Commit** `feat: manager decisions, their log, and the worker's prompt`

---

### Task 5: Worker clones from the task repository

**Files:**
- Modify: `internal/gitx/checkout.go` (or a new `internal/gitx/worker.go`)
- Test: `internal/gitx/worker_test.go`

**Interfaces:**
- Produces:
  - `func (v *Checkout) LendClone(ctx context.Context, dst, branch, commit string) (*Clone, error)`.
    - It makes `dst` with `git clone --shared --no-checkout` from `v.Dir`, then checks out a new `branch` at `commit`.
    - It sets the same things as `Owner.Clone`: no template, the identity copied from the owner through `v`'s config, `core.fsmonitor=false`, `gc.auto=0`, `maintenance.auto=false`.
    - It writes through a partial directory that is renamed into place.
    - After it returns, no gitx call runs git in `dst`.
  - `func (v *Checkout) Advance(ctx context.Context, branch, commit string) error`: moves `branch` in `v` to `commit`, which must already be in `v` and descend from the branch's tip. It never forces.

- [ ] **Step 1: Write the failing tests.**
  - `TestLendCloneWorks`: a worker commits in the clone. `v.FetchJob(ctx, clone, branch)` returns that commit. `v.Merge` merges it.
  - `TestLendCloneSharesObjects`: the clone's `objects/info/alternates` points into `v`.
  - `TestLentCloneRunsNothingOfTheWorker`: the worker sets `core.fsmonitor`, a `post-merge` hook and a filter driver in its clone. A fetch and a merge in `v` run none of them, checked with marker files.
  - `TestAdvanceRefusesNonDescendant`.
- [ ] **Step 2: Run them to see them fail. Step 3: Implement** by reusing `Owner.Clone`'s helpers. **Step 4: Verify. Step 5: Commit** `feat: worker clones that share the task repository's objects`

---

### Task 6: The task repository, workers and merging

**Files:**
- Create: `internal/engine/task.go` (the task repository and pieces), `internal/engine/workers.go` (the work and merge phases), `internal/engine/manager.go` (calling the manager for a decision), and tests `internal/engine/workers_test.go`, `internal/engine/manager_test.go`
- Modify: `internal/engine/planstep.go` (the planner reads the task repository, not `clone/`), `internal/engine/engine.go` (`clonePath` becomes `taskPath`; the memory dir maps `worker-<k>` to `worker`), and the test helpers

**Interfaces:**
- Consumes: Tasks 1, 4 and 5.
- Produces, in `internal/engine`:
  ```go
  func (e *Engine) taskRepo(ctx context.Context, j job.Job, cfg config.Config) (*gitx.Checkout, error) // makes <job>/task on j.Branch at the base if missing
  func (e *Engine) decide(ctx context.Context, h *job.Handle, cfg config.Config, kind string, dir, prompt string, parse func(string) (any, error)) (json.RawMessage, error)
      // Returns the saved decision of (Pass, kind) if there is one. Otherwise runs a read-only manager step in dir,
      // retries once with the parse error, and appends the record before returning. errNoDecision means two bad replies.
  func (e *Engine) workPhase(ctx context.Context, h *job.Handle, cfg config.Config, approved plan.Plan, planMD string) error
      // Runs every pending piece's worker at once, at most cfg.Limits.Workers. Each runs in workers/<k> (LendClone at TaskHead),
      // with its transcript at passes/<n>/worker-<k>.jsonl and its PID file at <job>/worker-<k>.pid.
      // It marks each piece done (with Head) or failed (with Why: STUCK reason, nothing committed, uncommitted files, or the step's failure).
  func (e *Engine) mergePhase(ctx context.Context, h *job.Handle, cfg config.Config) error
      // Fetches each done piece's branch into the task repository and merges it into the task branch, in piece order.
      // A conflict aborts that merge and asks a "conflict" decision: redo means a new pending piece on the merged head
      // with the decision's instruction; otherwise the piece is dropped. It saves TaskHead after each merge.
  ```
- `<job>/clone/` goes away. The planner's read-only step runs in `<job>/task/`. The engine's trust note in `engine.go`'s package comment is updated to describe the task repository and worker clones.
- **Leftover processes:** a worker step's PID file sits in the job directory, so `killLeftovers` ends what an interrupted pass left running.

- [ ] **Step 1: Write the failing tests** (Review Focus 1 and 2):
  - `TestWorkersRunAtOnce`: two pieces. Each scripted worker sleeps briefly, then commits a different file. Both run within the time of one (a wall-clock bound). Both pieces are `done`, with their heads.
  - `TestWorkerThatCommitsNothing`: a worker ends without committing. Its piece is `failed`, with `Why` saying nothing was committed, and the other piece still merges.
  - `TestPiecesThatConflict`: two workers change the same line. The first merges. The manager is scripted with `{"redo": true, "instruction": "…"}`, so a third pending piece is added and the second is `conflict`. With `{"redo": false}`, the second piece is `dropped`.
  - `TestDecisionIsSavedBeforeItIsUsed`: a decision is in `decisions.jsonl`. Calling `decide` again for the same pass and kind makes no gateway call and returns it.
  - `TestManagerAskedAgainOnABadReply`: the first reply is invalid and the second valid. Two calls are made, and the second user message holds the parse error.
  - `TestWorkersNeverTouchTheTaskRepository`: a worker sets a hook in its clone. The merge in the task repository doesn't run it.
- [ ] **Step 2: Run them to see them fail. Step 3: Implement.** Run the workers as the reviewers run in `ask`: in parallel, with cost added from the step's own goroutine. **Step 4: Verify.** The full suite still passes. The old build stage still exists and still uses its own clone path until Task 7, so keep both paths compiling: `buildStep` may keep `openClone` against `<job>/task` only if that's simpler. Say what you did. **Step 5: Commit** `feat: a task repository, workers in parallel, and merging their work`

---

### Task 7: The working stage replaces build, check and review

**Files:**
- Create: `internal/engine/working.go` (the cycle driver) and `internal/engine/working_test.go`
- Modify: `internal/engine/run.go`, `checkstep.go` (verify takes the task head from the task repository), `reviewstep.go` (review as a phase), `rework.go`, `transitions.go`, `status.go`, `publishstep.go` (rework re-entry compares the task head), `internal/job/job.go`, `internal/config/config.go`
- Delete: `internal/engine/buildstep.go`'s builder and round code, `internal/prompt/build.tmpl`, `rebuild.tmpl` and `tester.tmpl`, the tester digest in `checkstep.go`, the `Building`, `Checking` and `Reviewing` stages, `Round`/`RoundsLeft`/`BuilderBegun`/`BuiltHead`, `Limits.Rounds`, and `Store.RoundDir`. Delete or rewrite every test that is about them.
- Test: `internal/engine/working_test.go`, plus the existing suites as rewritten

**Interfaces:**
- Consumes: Tasks 1 to 6.
- Produces: `func (e *Engine) workingStep(ctx context.Context, h *job.Handle, cfg config.Config) error`, which does the job's current phase and saves the next one.
  - **`next`:** call the manager's `decide("next", …)` with a `NextInput` built from the last pass. Then:
    - `stuck` makes the job stuck with that reason;
    - `replan` is Task 8; until then, make the job stuck with the reason;
    - `steps` are written with `plan.ReplaceSteps`, and `PlanHash` is updated in the same save;
    - `pieces` become the pass's `Pieces`, and the phase becomes `work`.

    In pass 2 and later, before that, record this pass's `OpenWork`: the red set and hashes from verify, the failures from this decision, and the findings counted from the integrity and review files. If `progress.Stalled(Progress, StallPasses)`, the job is stuck with `no progress in <n> passes in a row`, and the last gate report is in `stuck.md`.
  - **`work`:** `workPhase`, then `merge`.
  - **`merge`:** `mergePhase`. Nothing merged and nothing pending sends the job to `next` with a new pass. Otherwise the phase becomes `verify`.
  - **`verify`:** today's `verify`, with the job's commit taken from the task repository (`FetchFrom` the task repository at `TaskHead`). Afterwards the task branch advances to the verified head (base and foreign merges included), so the next pass's workers start from it. Then:
    - a stuck verdict makes the job stuck;
    - a `replan` verdict (base moved) goes to `plan-ready`;
    - findings (protected paths, links, red must-pass gates, a changed checkout) are saved to `passes/<n>/findings.md`, and the phase becomes `integrity`. Protected-path findings still make the job stuck, as today.
  - **`integrity`:** in plan 3 this is a pass-through to `review` when no must-pass gate is red, and to `next` otherwise. Task 8 adds the decision.
  - **`review`:** today's reviewers on the checked head. Every reviewer passing sends the job to `ready`, or `publishing` with `auto-publish`. Findings are saved, and the job goes to `next` with a new pass.
- **Approve and re-entry:**
  - `Approve` sets `working`, phase `next`, pass 1. `rework` restarts at `next` in a new pass, with the note and PR notes in `Notes`.
  - A stuck job resumes at the phase it stuck in. `Next` becomes the phase's name.
  - `status` shows `working` with `pass <n>, <phase>`, plus the red must-pass gates of the last verify.

- [ ] **Step 1: Write the failing tests** (Review Focus 3, 4 and 5):
  - `TestOnePassToReady`: one piece. The worker makes the must-pass gate green and the reviewers pass. The job ends `ready` with pass 1. `decisions.jsonl` has one `next` record.
  - `TestRedGateTakesAnotherPass`: pass 1 leaves the gate red. The manager's second `next` gets the gate's output and gives a new piece. Pass 2 turns it green.
  - `TestPassSurvivesACrash`: stop the run, with a cancelled ctx, after one of two workers finished. The next run doesn't call the finished worker again, merges it once, and asks no `next` decision again.
  - `TestRedGateThatDoesNotMoveStalls`: the gate output is identical every pass, and the manager claims fewer failures each time. The job is stuck after `stall-passes: 2`, with `no progress in 2 passes in a row`.
  - `TestReviewFindingsThatDoNotShrinkStall`: the gates are green, and the reviewers keep finding the same two problems. Stuck after the limit.
  - `TestManagerWithoutAUsableDecision`: two bad replies make the job stuck with the parse error. A second job in the same run still goes on.
  - `TestStepsChangeWithoutTheOwner`: the manager's `next` gives new steps. `plan.md` has them, `PlanHash` matches, and the job is not sent to `plan-ready`.
- [ ] **Step 2: Run them to see them fail. Step 3: Implement**, then delete the old stages and roles and fix every suite that used them. This is the largest task. Keep the existing verify, review, publish and base-moved tests passing by porting them to the working stage, not by deleting them. Delete only the tests whose subject is the removed builder rounds, the tester and the round limit, and list each one in the report. **Step 4: Verify.** Run the full suite, lint and gofmt. **Step 5: Commit** (more than one commit is fine) `feat!: a manager runs each job in passes, until green or stalled`

---

### Task 8: The integrity check and replanning

**Files:**
- Modify: `internal/engine/working.go`, `internal/engine/reviewstep.go` (remove the reviewers' "Gates this job may leave red" section; the integrity check owns it now), `internal/review/builtin/spec.md` (remove the "no worse" bullet), `internal/prompt/review.tmpl`
- Test: `internal/engine/working_test.go`, `internal/review/review_test.go`

**Interfaces:**
- Consumes: `decide.ParseIntegrity`, `prompt.ManagerIntegrity`, `notThisTaskReport`, `plan.SameExceptSteps`.
- Produces:
  - **The `integrity` phase.** Run the manager's `decide("integrity", …)` in the verify checkout, with the diff from the base, the marked gate report and the not-this-task report. Its findings are saved to `passes/<n>/integrity.md`. With findings or a red must-pass gate, the job goes to `next`, and the findings count as open work. Otherwise it goes to `review`.
  - **Replanning.** A `next` decision with `replan` handles the manager's plan:
    - if it differs from the current plan only in Steps (`SameExceptSteps`), it is applied as steps are;
    - otherwise the current `plan.md` is kept as `plan.previous.md`, the manager's plan becomes `plan.md`, and the job goes to `plan-ready` with `the manager changed the plan: <reason>`.

    A replan plan that doesn't parse counts as a bad reply, and is asked again once.

- [ ] **Step 1: Write the failing tests.**
  - `TestIntegrityFindingsGoBackToTheWorkers`: the worker deletes a test to turn a gate green. The manager is scripted to flag it. The next pass's `NextInput` holds the finding, and the job doesn't reach `review`.
  - `TestIntegrityCheckSeesGatesLeftRed`: the integrity prompt has the not-this-task gate's base and current output, and the changed files.
  - `TestReplanThatNeedsTheOwner`: the manager changes a criterion. The job goes to `plan-ready`, and `plan.previous.md` is the old plan.
  - `TestReplanOfStepsOnly`: the job goes on without the owner.
  - `TestReviewersNoLongerGetTheLeftRedSection`, and the `spec.md` text no longer has the "no worse" bullet.
- [ ] **Step 2: Run them to see them fail. Step 3: Implement. Step 4: Verify. Step 5: Commit** `feat: the manager checks for ways around the gates, and replans`

---

### Task 9: Steering, the tui and show

**Files:**
- Modify: `internal/engine/engine.go` (`Steer`), `internal/tui/agent.go`, `internal/tui/jobs.go`, `internal/tui/ready.go`, `internal/cli/show.go`, `internal/cli/cli.go` (status)
- Test: `internal/engine/steer_test.go`, `internal/tui/*_test.go`, `internal/cli/cli_test.go`

**Interfaces:**
- Produces:
  - **Steering:** `Steer(id, note) bool` queues the note for the job's next manager decision. It returns true when the job is `working`, and false otherwise. The note is persisted into `job.Notes` by the next `decide`, and cleared once that decision is saved. Running workers are not steered.
  - **The tui job view** lists, per pass:
    - the manager's decisions, each with its kind and a one-line summary from `decisions.jsonl`;
    - each worker's transcript (`worker-<k>.jsonl`) with its piece's instruction;
    - each reviewer's transcript.

    It replays them, and follows them live as before. The steer line says `note for the manager's next decision`.
  - **The ready gate** reads `passes/<n>/gates/`.
  - **`factory show <id>`** prints `decisions.jsonl`'s path and the last decision's kind and summary.
  - **`factory status`** shows `working (pass 2, verify)` and the red must-pass gates.

- [ ] **Step 1: Write the failing tests.**
  - `TestSteerReachesTheNextDecision`: a note sent while a worker runs shows up in the next `next` prompt, and `job.Notes` is empty afterwards.
  - A tui test: the job view lists a pass's manager decision and two workers, by name and summary.
  - `TestStatusShowsPassAndRedGates`.
  - `TestShowPrintsTheLastDecision`.
- [ ] **Step 2: Run them to see them fail. Step 3: Implement. Step 4: Verify. Step 5: Commit** `feat: steer the manager, and see its decisions and workers`

---

### Task 10: Docs and skill for the manager

**Files:**
- Modify: `docs/factory.md`, `internal/cli/skill.md`, `README.md` (the factory section)
- Test: `internal/cli/skill_test.go`

- [ ] **Step 1: Write the docs.**
  - **The cycle:** in "Stages" and a new section "How a job is worked", describe the cycle (next, work, merge, verify, integrity, review) in plain words. Cover:
    - the pieces and `limits.workers`;
    - the worker clones;
    - `decisions.jsonl`;
    - progress, with the exact rule from Global Constraints;
    - the stall after `limits.stall-passes`;
    - Steps changing without you, while any other change comes back to you with `plan.previous.md`.
  - **Steering:** a note goes to the manager's next decision.
  - **Config:** the config table gains `limits.workers` and `limits.stall-passes`, and loses `limits.rounds`.
  - **"Where files are":** `task/`, `workers/<k>/`, `passes/<n>/` and `decisions.jsonl`.
  - **"Stuck and rework":** the new reasons, which are no progress, no usable decision, and the manager stuck.
  - **`skill.md`:** `status` shows the pass, and a stuck job's reason may be "no progress".
- [ ] **Step 2: Verify.** Run `grep -n -i "round\|builder\|tester" docs/factory.md internal/cli/skill.md`. Expected: no line about the removed roles or rounds, though "round trip" in prose is fine. Run `go test ./internal/cli -run Skill -count=1`. Expected: PASS.
- [ ] **Step 3: Commit** `docs: a manager runs each job in passes`
