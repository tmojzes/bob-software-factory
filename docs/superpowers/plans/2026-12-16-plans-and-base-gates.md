# Plans and Base Gates (Managed Tasks, Plan 2 of 4) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every job has a plan that the owner approves in place of today's spec. Before the plan is written, the gates run on the base. The plan says, for each gate that is red there, whether this job must turn it green or leave it ("not this task"). A run then holds the job to exactly that, including when the base moves.

**Architecture:** This builds on today's single-builder pipeline (plan, approve, build, check, review, ready). The spec becomes the plan, with three new sections: Gates, Gate files and Steps. A cache of gate runs per base commit gives the states at the base. The check step fails a round only on `must pass` gates. The spec reviewer checks that `not this task` gates got no worse in the files the job touches; plan 3 moves that check to the manager. The manager, worker clones and the no-progress stop are plan 3.

**Tech Stack:** Go 1.26, `go.yaml.in/yaml/v3`, the existing `internal/check`, `internal/gitx`, `internal/job` and `internal/fakegw` packages.

**Spec:** `docs/superpowers/specs/2026-12-15-managed-tasks-design.md`: sections "The task and its plan", "Protected paths" and "Stages". "When the base moves" is under "The task and its plan".

## Global Constraints

- Nobody uses the factory yet. **No migration or back-compat work:** don't read old `spec.md` job files, don't keep old stage names, and don't add upgrade docs. Change formats freely.
- Every gate that is green at the base is `must pass`. A plan may not mark one otherwise. Code enforces this.
- `not this task` is allowed only for a gate that is red at the base, and needs a one-line reason. Such a gate need not turn green, but the job may not make it worse in files it changes. Fixing old failures along the way is allowed, not required.
- Plan sections, in this order: Goal, Out of scope, Gates, Acceptance criteria, Proof, Steps, Unproven cloud behaviour, Gate files, Protected paths, Open questions.
- "Gate files" protects; "Protected paths" permits. Naming a gate file never unlocks it.
- The base's gate states belong to one base commit. When the base moves:
  - a `not this task` gate that is now green on the base becomes `must pass` automatically;
  - a gate that was green and is now red sends the job back to `plan-ready` for the owner's choice. Nothing is assigned silently.
- Gate runs on a base are cached per base commit and gate list, so jobs share them.
- Stages after this plan: `queued`, `planning`, `plan-ready`, `approved`, `rework`, `building`, `checking`, `reviewing`, `ready`, `publishing`, `pr-open`, `stuck`, `done`, `closed`, `dropped`. Plan 3 replaces building, checking and reviewing with `working`.
- `golangci-lint run` reports 0 issues and `gofmt -l internal cmd` prints nothing at the end of every task. The full suite is `go test ./... -count=1 -timeout 30m`; the engine package takes about 11 minutes.
- Plain, short sentences in comments, messages and docs. Commits use `type: summary` and end with `Co-Authored-By: Claude Code <noreply@anthropic.com>`.

## Review Focus

1. **A gate command with a backtick, colon or comma in it** (``echo `date`: a, b``) must survive a round trip through the Gates section. Pinned in Task 3 (`TestGatesSectionRoundTrips`).
2. **The base moves between `factory plan` and `factory approve`, and someone else broke a green gate.** `approve` refuses, and `plan.md` gets that gate back as unassigned with its new state. The owner sees which gate and why. Pinned in Task 5 (`TestApproveAfterTheBaseBrokeAGate`).
3. **The config's gate list changed after planning** (a gate added or removed). Approval and the check step rebuild the Gates section. Choices for red gates that are unchanged and still red are kept. A new red gate is unassigned, and a new green one is `must pass`. Pinned in Task 5 (`TestApproveAfterTheGatesChanged`).
4. **Two jobs planned on the same base.** The gates run once. Pinned in Task 4 (`TestBaseGatesRunOncePerBase`).
5. **A gate that times out or cannot start on the base** counts as red, and planning goes on. Pinned in Task 4 (`TestBaseGateThatTimesOutIsRed`).

---

### Task 1: Spec becomes plan

A rename with no change in behaviour.

**Files:**
- Move: `internal/spec/` → `internal/plan/` (package `plan`; `spec.go` → `plan.go`, `template.md`, tests)
- Move: `internal/prompt/spec.tmpl` → `internal/prompt/plan.tmpl`; `internal/engine/specstep.go` → `internal/engine/planstep.go`, `specstep_test.go` → `planstep_test.go`
- Modify: every user of `spec.`, `SpecHash`, `Specing`, `SpecReady`, `specFile`, `runtime.SpecWriter`, `spec-events.jsonl`, `spec.rejected-N.md`, `WriteSpecs`, `toSpecReady`, `errSpecChanged`, `specCurrent`, `approvedSpec`; `internal/cli/cli.go` (command `spec` → `plan`), `show.go`, `skill.md`, `internal/tui/*.go`, `docs/factory.md`, `README.md`
- Test: every test that uses these names

**Interfaces:**
- Produces:
  - package `plan` with `type Plan struct` (today's `Spec` fields), `func Parse(md string) (Plan, error)`, `func (p Plan) Approvable() error`, `func Template() string`, `func Hash([]byte) string`, `func Extract(string) string` and `type ProtectedPath`;
  - `job.Planning Stage = "planning"`, `job.PlanReady Stage = "plan-ready"`, `job.Job.PlanHash`;
  - `runtime.Planner Agent = "planner"`; `prompt.Plan(feature, tmpl, rejectReason, parseError string, protected []string) string`, rendering `plan.tmpl`, which starts with `ROLE: planner`;
  - engine: `func (e *Engine) WritePlans(ctx) error`, `planFile = "plan.md"`, transcript `plan-events.jsonl`, rejected plans kept as `plan.rejected-<n>.md`;
  - CLI: `factory plan` (write the plan of every queued job), `factory show <id>` (prints the plan first), `approve` and `reject` (say "plan"). There is no `spec` command.
- The built-in reviewer named `spec` keeps its name and its file: it reviews compliance with the plan's criteria. Only change its wording where it says "spec" to "plan".

- [ ] **Step 1: Rename the package and the files with `git mv`**, then fix the imports and identifiers until `go build ./...` passes.
- [ ] **Step 2: Rename the user-visible words.** "spec" becomes "plan" in messages, help, `stuck.md` texts, the `tui`, `skill.md`, the README and `docs/factory.md`, including the stage table and the daily loop. "spec writer" becomes "planner". The prompt text in `plan.tmpl` says "plan" where it said "spec". Don't add any of plan 2's new content yet.
- [ ] **Step 3: Update the tests.** Fake-gateway rules that match `ROLE: spec-writer` now match `ROLE: planner`. Fixtures write `plan.md`. CLI tests call `factory plan`.
- [ ] **Step 4: Verify**

Run: `grep -rn -i "spec" internal cmd docs/factory.md README.md | grep -v -e 'internal/review/builtin/spec.md' -e '"spec"' -e 'reviewer.*spec'`
Expected: only lines that are about the `spec` reviewer, or that name the design spec's path.

Run: `go build ./... && go vet ./... && golangci-lint run && gofmt -l internal cmd && go test ./... -count=1 -timeout 30m`
Expected: all pass, 0 issues, gofmt prints nothing.

- [ ] **Step 5: Commit** `refactor!: the spec is the plan, written by the planner`

---

### Task 2: Checks become gates in what the owner reads

A rename with no change in behaviour, of words only.

**Files:**
- Modify: `internal/check/check.go` (`Report` texts), `internal/engine/checkstep.go`, `reviewstep.go`, `publishstep.go`, `engine.go` (messages, `stuck.md` texts, findings texts), `internal/forge/body.go` (PR body), `internal/prompt/*.tmpl` (the tester and builder texts), `internal/tui/ready.go`, `docs/factory.md`
- Test: the tests that pin these texts

**Interfaces:**
- Produces: no new identifiers. Text changes only. The package `check`, `check.Outcome`, `checks.json` and the `checking` stage keep their names.

- [ ] **Step 1: Change the words.** Wherever a message, finding, report, PR body, prompt or doc means the configured commands, "check"/"checks" becomes "gate"/"gates". Examples:
  - "No checks ran." → "No gates ran."
  - "All 3 checks passed" → "All 3 gates passed"
  - "Running the checks changed tracked files" → "Running the gates changed tracked files"
  - "the check %q has not passed" → "the gate %q has not passed"

  GitHub's own "CI checks", and the stage name `checking`, stay.
- [ ] **Step 2: Update the pinned texts in the tests.**
- [ ] **Step 3: Verify**

Run: `grep -rn -i -E "\bchecks?\b" internal --include='*.go' --include='*.tmpl' | grep -v _test.go | grep -v -i -e "CI check" -e "package check" -e "check\.\(Run\|Outcome\|Report\)"`, then read what is left.
Expected: only code identifiers, comments about code, and CI wording. Then the same full verification as Task 1, all passing.

- [ ] **Step 4: Commit** `refactor: the owner reads gates, not checks`

---

### Task 3: Gates, Gate files and Steps in the plan

**Files:**
- Modify: `internal/plan/plan.go`, `internal/plan/template.md`, `internal/config/config.go` (export the check of one protected entry)
- Create: `internal/plan/gates.go` (the Gates section: types, parsing, rendering, reconciling)
- Test: `internal/plan/plan_test.go`, `internal/plan/gates_test.go`, `internal/config/config_test.go`

**Interfaces:**
- Consumes: package `plan` from Task 1.
- Produces:
  ```go
  // in package plan
  type GateState struct { Command string; Green bool }       // a gate's state at a base commit
  type Gate struct {
      Command   string
      RedAtBase bool
      MustPass  bool
      Reason    string   // set only for not this task
  }
  // Plan gets:
  //   Gates []Gate; GateFiles []string; Steps []string
  //   Unassigned []string   // commands of red gates with no choice yet
  func GatesSection(states []GateState, kept []Gate) string
  func ReplaceGates(md, section string) (string, error)
  func (p Plan) CheckGates(states []GateState) error
  func Reconcile(p Plan, states []GateState) (section string, unassigned []string)
  // in package config
  func CheckProtectedEntry(entry string) error   // the per-entry rules of `protected`, as parse applies them today
  ```
- Line format of the Gates section, one per configured gate, in config order:
  - `` - `task test`: green at base, must pass ``
  - `` - `task lint`: red at base, must pass ``
  - `` - `task lint`: red at base, not this task: lint debt is fixed separately ``
  - `` - `task lint`: red at base, <must pass | not this task: reason> `` (unassigned)

  The command is a CommonMark code span. A command that contains backticks is wrapped in a longer run of backticks, padded with a space, so that any command round-trips.

- [ ] **Step 1: Write the failing tests**

```go
func TestGatesSectionRoundTrips(t *testing.T) {
	// For the commands "task test", "echo `date`: a, b", "x``y" and "- not a list":
	// GatesSection([]GateState{{cmd, true}}, nil) put into a valid plan's "## Gates"
	// parses back to Gates == []Gate{{Command: cmd, MustPass: true}}.
}
func TestParseGates(t *testing.T) {
	// The three line forms above parse to the three Gate values.
	// The placeholder form parses, with Unassigned == []string{"task lint"}, and Approvable() errors naming the gate.
	// "not this task" with no reason, an unknown state word, or a line without a code span is an error naming the line.
}
func TestCheckGates(t *testing.T) {
	states := []GateState{{"task test", true}, {"task lint", false}}
	// ok: test must pass; lint must pass or not this task.
	// errors (each names the gate): test marked not this task; lint written as green;
	// a gate missing; a gate not in states; the order differing from states.
}
func TestReconcile(t *testing.T) {
	// kept choice "lint: not this task: debt" + lint still red -> kept.
	// lint now green -> "green at base, must pass", unassigned empty.
	// test was green, now red -> placeholder line, unassigned == ["task test"].
	// a new red gate in states -> placeholder; a gate no longer in states -> dropped.
}
func TestParseGateFilesAndSteps(t *testing.T) {
	// "## Gate files" with "- Taskfile.yml", "- .golangci.yml", "- '**/eslint.config.*'", "- none" variants.
	// Entries are validated by config.CheckProtectedEntry; "**/a/b" is an error naming the entry.
	// "## Steps": a numbered list, at least one item ("- none" is an error: a plan has steps).
}
func TestPlanSectionOrder(t *testing.T) {
	// Template() has the ten headings in the Global Constraints order, and parses after its placeholders are filled.
}
```
In `config_test.go`, `TestCheckProtectedEntry` takes the valid and invalid entries that today's `protected` tests use, and gives the same verdicts and messages.

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/plan ./internal/config -count=1`
Expected: FAIL. It doesn't compile, because `GatesSection`, `Gate` and `CheckProtectedEntry` don't exist.

- [ ] **Step 3: Implement them.**
  - `CheckProtectedEntry` is today's per-entry loop body in `config.parse`. `parse` then calls it.
  - The template gets Gates (after Out of scope), Steps (after Proof) and Gate files (before Protected paths). Each has guidance lines in the template's style:
    - **Gates:** "Filled in for you with every gate and its state at the base. For each red gate, replace the choice with `must pass` or `not this task: <reason>`. Do not change green gates."
    - **Steps:** "The steps you intend, in order, for the builder."
    - **Gate files:** "The files the gates depend on: task runner files, linter, test and build configuration, scripts a gate runs. They become protected for this job. Same syntax as `protected` in the config. Write `- none` if nothing."
  - `Plan.Approvable()` also refuses unassigned gates: `gates need a choice before approval: <cmds>`.

- [ ] **Step 4: Run the tests and lint**

Run: `go test ./internal/plan ./internal/config -count=1 && golangci-lint run ./internal/plan/... ./internal/config/...`
Expected: PASS, 0 issues. Engine and CLI tests that build plans need a Gates section from here on. Fix their fixture plans (for example `planText` in `internal/engine/helpers_test.go`) so the full suite passes with `- \`true\`: green at base, must pass` and a one-step Steps section.

- [ ] **Step 5: Commit** `feat: plans name each gate's state and choice, the gate files and the steps`

---

### Task 4: Gates run on the base before planning

**Files:**
- Create: `internal/engine/basegates.go`, `internal/engine/basegates_test.go`
- Modify: `internal/engine/planstep.go`, `internal/prompt/prompt.go`, `internal/prompt/plan.tmpl`, `internal/job/job.go`, `internal/job/store.go` (an exported waiting file lock)
- Test: `internal/engine/basegates_test.go`, `internal/engine/planstep_test.go`

**Interfaces:**
- Consumes: `plan.GateState`, `plan.GatesSection`, `(plan.Plan).CheckGates` (Task 3).
- Produces:
  ```go
  // internal/engine/basegates.go
  type baseRun struct {
      Commit   string
      Outcomes []check.Outcome   // one per cfg.Gates entry, in order
  }
  func (r baseRun) States() []plan.GateState
  func (e *Engine) baseGates(ctx context.Context, cfg config.Config, commit string) (baseRun, error)
  // internal/job
  func (s *Store) Lock(name string) (release func(), err error) // waits; a lock file beside the job directories
  // job.Job gets: GatesBase string  // the base commit the plan's gate states are from
  // prompt.Plan gains: gates, redReport string  (rendered Gates section; check.Report of the red gates at the base)
  ```
- Cache: beside the job directories, like `memory/`: `base-gates/<key>/`, where `key` is the first 16 hex characters of sha256 over `commit + "\x00" + strings.Join(cfg.Gates, "\x00")`. Inside are `check.Run`'s `checks.json` and `<n>.log`. A run takes the lock `base-gates-<key>`, and reads `checks.json` if a complete one is there. A cached run is complete when it has one outcome per gate. The checkout the gates ran in is removed afterwards. Only the outputs are kept.
- The checkout: a fresh one, as `freshCheckout` makes it (`NewCheckout`, `FetchBase`), with the base commit checked out on a branch of the program's own. No job sources are merged. Timeout: `cfg.Limits.StepTimeout` per gate. PID file: `base-gates/<key>.pid`, so `killLeftovers`-style cleanup can find it.

- [ ] **Step 1: Write the failing tests**

```go
func TestBaseGatesRunOncePerBase(t *testing.T) {
	// Config gates: ["echo ran >> $COUNT_FILE; true", "false"] (COUNT_FILE outside the repo).
	// Two jobs queued; f.engine.WritePlans with the planner scripted to reply a valid plan.
	// COUNT_FILE has exactly one line. Both jobs' GatesBase == origin/main's commit.
	// The planner prompt of each contains the Gates section with
	// "`false`: red at base, <must pass | not this task: reason>" and the red gate's output.
}
func TestBaseGateThatTimesOutIsRed(t *testing.T) {
	// A gate "sleep 5" with step-timeout 1s, and a gate "no-such-command-xyz".
	// Both are red in States(). Planning proceeds, and the prompt shows them red.
}
func TestPlanThatMisstatesAGateIsAskedAgain(t *testing.T) {
	// The first planner reply marks the green gate "not this task"; the second is right.
	// Two planner calls. The second user message contains CheckGates's error. plan.md holds the second.
}
func TestBaseGatesAfterTheGatesChange(t *testing.T) {
	// The same commit with a different cfg.Gates runs again (another key); the first run's outputs stay.
}
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/engine -run 'BaseGate|MisstatesAGate' -count=1`
Expected: FAIL. It doesn't compile, because `baseGates` and `GatesBase` don't exist.

- [ ] **Step 3: Implement it.** In `planStep`:
  - after the config is loaded, fetch the base and take its commit (`e.Owner.Fetch` and `RemoteHead`, or what `freshClone` already gets);
  - run `baseGates`, save `GatesBase` on the job, and render `plan.GatesSection(run.States(), nil)` and `check.Report` of the red outcomes into the prompt;
  - after `plan.Parse`, call `CheckGates(run.States())`. Treat its error like a parse error: ask again once with it, then the job is stuck at `queued` as today.

  The planner prompt gets "The gates, as they are on the base now:" with the section, and "What the red gates printed:" with the report.

- [ ] **Step 4: Run the tests, then the full suite and lint**

Run: `go test ./internal/engine -run 'BaseGate|MisstatesAGate|Plan' -count=1`, then the full verification.
Expected: PASS; 0 lint issues.

- [ ] **Step 5: Commit** `feat: the gates run on the base before the plan is written, once per base`

---

### Task 5: Approval holds the plan to the base as it is now

**Files:**
- Modify: `internal/engine/transitions.go` (`Approve`), `internal/engine/basegates.go` (a shared reconcile step)
- Test: `internal/engine/transitions_test.go`

**Interfaces:**
- Consumes: `baseGates`, `plan.Reconcile`, `plan.ReplaceGates`, `job.Job.GatesBase` (Tasks 3, 4).
- Produces:
  ```go
  // reconcileBase runs the gates on base if it differs from j.GatesBase, or if cfg's gates differ from the plan's,
  // and writes the reconciled Gates section into plan.md. It returns the plan as written, and
  // the unassigned gates (empty when the job can go on). It saves GatesBase and, when plan.md
  // changed, says so on Out with one line per gate that changed.
  func (e *Engine) reconcileBase(ctx context.Context, h *job.Handle, cfg config.Config, base string) (md string, unassigned []string, err error)
  ```

- [ ] **Step 1: Write the failing tests**

```go
func TestApproveAfterTheBaseBrokeAGate(t *testing.T) {
	// Planned with gate "test -f ok" green (the base has ok). Upstream then deletes ok.
	// factory approve fails, with the error naming `test -f ok` and saying to choose must pass or not this task in plan.md.
	// The job stays plan-ready. plan.md now has "`test -f ok`: red at base, <must pass | not this task: reason>".
	// The owner writes "not this task: broken upstream"; approve succeeds.
}
func TestApproveAfterAGateTurnedGreen(t *testing.T) {
	// Planned with "test -f ok" red and "not this task". Upstream adds ok.
	// approve succeeds; plan.md says "green at base, must pass"; Out says that gate must pass now;
	// PlanHash is the hash of plan.md as rewritten.
}
func TestApproveAfterTheGatesChanged(t *testing.T) {
	// The config adds a red gate after planning: approve fails, naming it as unassigned.
	// The config removes a gate: its line is gone from plan.md, and approve succeeds.
}
func TestApproveRefusesAGreenGateLeftAside(t *testing.T) {
	// The owner edits a green gate to "not this task": approve fails with CheckGates's error naming it.
}
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/engine -run 'TestApprove' -count=1`
Expected: the new tests fail. Approve doesn't look at the base yet.

- [ ] **Step 3: Implement it.** In `Approve`, after the plan parses and before `Approvable`:
  1. fetch the base;
  2. call `reconcileBase`;
  3. re-parse what it wrote;
  4. call `CheckGates` against the states it used;
  5. then `Approvable`.

  The hash that is saved is that of `plan.md` as reconciled. An unassigned gate's error comes from `Approvable`, with the job left at `plan-ready` and `plan.md` rewritten. That way the owner sees what to choose.

- [ ] **Step 4: Run the tests, the full suite and lint.** Expected: all pass, 0 issues.

- [ ] **Step 5: Commit** `feat: approval holds the plan to the gates on the base as it is now`

---

### Task 6: The check step holds the job to its plan

**Files:**
- Modify: `internal/engine/checkstep.go` (`verify`, `inspect`, `afterChecks`, `digest`), `internal/engine/buildstep.go` (the builder's protected list), `internal/engine/publishstep.go` (`prove`), `internal/forge/body.go`, `internal/cli/show.go`
- Test: `internal/engine/check_test.go`, `internal/engine/publish_test.go`, `internal/forge/body_test.go`, `internal/cli/cli_test.go` (show)

**Interfaces:**
- Consumes: `plan.Plan.Gates`, `GateFiles`, `Protected`; `reconcileBase` (Task 5).
- Produces:
  - `func mustPass(p plan.Plan) map[string]bool`, keyed by command;
  - `forge.Evidence` (the type that holds `Checks []check.Outcome` today) gets `NotThisTask map[string]bool`, which the body marks "(not this task)";
  - `factory show <id>` prints, after the plan's path and before its text, a table: gate | at base (short commit) | choice | last run. "Last run" is `passed`, `failed` or `-`, from the newest round's `checks.json`.

- [ ] **Step 1: Write the failing tests**

```go
func TestNotThisTaskGateDoesNotFailTheRound(t *testing.T) {
	// Gates "true" (must pass) and "false" (red at base, not this task): the round passes to reviewing.
	// The round's checks.json has both outcomes.
}
func TestMustPassRedGateFailsTheRound(t *testing.T) {
	// "false" marked must pass: the round fails; the findings and the tester digest name only that gate.
}
func TestGateFilesAreProtected(t *testing.T) {
	// The plan lists "Gate files: - Makefile". The builder commits a change to Makefile:
	// the job is stuck for a protected path, as with config-protected paths. The builder's
	// request has Makefile in Protected. If the plan's Protected paths also names Makefile, it is allowed.
}
func TestBaseMovedDuringChecksBrokeAGate(t *testing.T) {
	// After approval, upstream breaks a green gate on main. The check step sends the job to plan-ready,
	// with plan.md showing the gate unassigned. Nothing is reviewed.
}
func TestBaseMovedDuringChecksPromotesAGate(t *testing.T) {
	// A not-this-task gate turns green on main. The check step rewrites the plan with it as must pass and goes on,
	// so that gate now fails the round if the job's code makes it red.
}
func TestPublishNeedsOnlyMustPass(t *testing.T) {
	// A job with a failed not-this-task gate is proven and published. The PR body marks that gate "(not this task)".
}
```
In `cli_test.go`: `TestShowPrintsTheGates` covers the table's columns and values for one green must-pass gate and one red not-this-task gate.

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/engine ./internal/forge ./internal/cli -run 'NotThisTask|MustPassRed|GateFiles|BaseMovedDuring|PublishNeedsOnly|ShowPrintsTheGates' -count=1`
Expected: FAIL.

- [ ] **Step 3: Implement it.**
  - **`verify`, after `freshCheckout` returns the base commit:** call `reconcileBase`. Unassigned gates: rewrite `plan.md` as it did, then return a verdict that sends the job to `plan-ready`, using `toPlanReady`'s message about which gate broke on the base. Otherwise, a rewritten plan updates `PlanHash`, and the step goes on with the re-parsed plan.
  - **`inspect`:** the protected list is `config.WithAlwaysProtected(cfg.Protected)` plus `approved.GateFiles`, and the allowed list is `approved.Protected`, as today.
  - **`afterChecks` and the digest:** look only at failed `must pass` gates. The report lists every gate, marking each one that isn't required "not this task".
  - **The builder's `runtime.Request.Protected`:** add `GateFiles`, and give it to the prompt's protected list as well.
  - **`prove`:** require every `must pass` gate to have passed. `allRan` is unchanged.

- [ ] **Step 4: Run the tests, the full suite and lint.** Expected: all pass, 0 issues.

- [ ] **Step 5: Commit** `feat: a round fails only on must-pass gates, and gate files are protected`

---

### Task 7: Not-this-task gates get no worse

**Files:**
- Modify: `internal/engine/reviewstep.go`, `internal/prompt/prompt.go`, `internal/prompt/review.tmpl`, `internal/review/builtin/spec.md`
- Test: `internal/engine/review_test.go`, `internal/prompt/prompt_test.go`, `internal/review/review_test.go`

**Interfaces:**
- Consumes: `baseRun` (Task 4), `mustPass` (Task 6), `job.GatesBase`.
- Produces:
  - `prompt.Review(r review.Reviewer, planMD, diff, gateReport, notThisTask, problem string) string`;
  - `func notThisTaskReport(base baseRun, now []check.Outcome, keep map[string]bool, changed []string) string`. For each not-this-task gate, it gives the end of its output at the base and now, and the list of files the job changed. It returns "" when there is no such gate.

- [ ] **Step 1: Write the failing tests**

```go
func TestReviewersSeeNotThisTaskGates(t *testing.T) {
	// A not-this-task gate prints "base-failure" on the base and "base-failure\nnew-failure in a.go" on the job.
	// Every reviewer's prompt has a section with both outputs and "a.go" among the changed files.
	// A job with no such gate has no such section.
}
```
In `review_test.go`, `TestSpecReviewerChecksNotThisTaskGates` asserts that the built-in `spec` text has the sentence about new failures in changed files.

- [ ] **Step 2: Run them to see them fail.** Expected: FAIL.

- [ ] **Step 3: Implement it.**
  - **`spec.md`:** add the bullet "For each gate the plan marks not this task: compare its output at the base with its output now. A failure that is new and is in a file the change touches merits CHANGES. Old failures, and fixes of them, do not."
  - **`review.tmpl`:** render the section under the heading "Gates this job may leave red", only when it isn't empty.
  - The base run comes from the cache through `baseGates`, for `j.GatesBase`.

- [ ] **Step 4: Run the tests, the full suite and lint.** Expected: all pass, 0 issues.

- [ ] **Step 5: Commit** `feat: reviewers check that gates left red get no worse`

---

### Task 8: Docs and skill for plans and base gates

**Files:**
- Modify: `docs/factory.md`, `internal/cli/skill.md`, `README.md` (the factory section, if it names specs)
- Test: `internal/cli/skill_test.go` (it compares the installed skill with `skill.md`)

- [ ] **Step 1: Write the docs.** In `docs/factory.md`:
  - **The daily loop:** `factory plan`. The gates run on the base first, once per base commit, which can take as long as your gates take. The planner writes a plan. In it you choose, for each red gate, `must pass` or `not this task`.
  - **A section "The plan":** the ten sections, in the order of Global Constraints, with the Gates line forms, Gate files versus Protected paths, and Steps.
  - **Stages:** `planning` and `plan-ready`.
  - **"When the base moves":** the two rules from Global Constraints, and that `approve` and the check step apply them.
  - **What a round needs:** only `must pass` gates; reviewers check that the others get no worse in changed files.
  - **"New repos" and the red-gate sentence:** replace "every job must make every gate pass" with the plan's choice.
  - **The upgrade notes:** remove "Upgrading from the bob-CLI factory" and the old-config paragraph from the docs. Nobody upgrades.

  In `skill.md`: `factory plan`. Before `approve`, show the plan, the gate table (`factory show`), the red gates' choices and the open questions.
- [ ] **Step 2: Verify**

Run: `grep -n -i "spec" docs/factory.md internal/cli/skill.md README.md`
Expected: only the `spec` reviewer.

Run: `go test ./internal/cli -run Skill -count=1`
Expected: PASS.
- [ ] **Step 3: Commit** `docs: plans, base gates and choices for red gates`
