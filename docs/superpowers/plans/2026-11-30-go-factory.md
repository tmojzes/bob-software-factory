# Go Factory Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A Go program, `factory`, that takes an approved spec to a checked, reviewed pull request by running Bob one step at a time, with no human input in between.

**Architecture:** A state machine over job files on disk. Each step (spec, build, check, review, publish) is ordinary Go that calls `bob run`, `git`, `gh` or the repo's own checks, saves the outcome, and picks the next stage. Bob only writes specs, code and reviews; it never decides what happens next.

**Tech Stack:** Go 1.26+, standard library, `go.yaml.in/yaml/v3`, `golang.org/x/sync/errgroup`. External programs on `PATH`: `bob` 2.1.0+, `git`, `gh`.

**Spec:** `docs/superpowers/specs/2026-11-30-go-factory-design.md`

## Global Constraints

- Module path `github.com/tmojzes/bob-software-factory`, `go 1.26.0`, code in `cmd/factory` and `internal/`. No other dependencies.
- Do not change `index.html`, `app.js`, `styles.css`, `prompt.md`, `prompt.txt` or `factory/`.
- Nothing repo-specific or company-specific in code, tests or docs. This repo is public.
- The factory never merges a PR and never force-pushes.
- No containment beyond a per-job clone and `--command-security`.
- No test calls real Bob, real `gh` or the network. All tests pass with `go test -race ./...`.
- Bob authenticates with `BOB_API_KEY` from the environment. It is never stored, printed, logged or committed.
- Job files live under `${XDG_STATE_HOME:-~/.local/state}/factory/<repo-id>/<job-id>/`, never in a repo.
- Config and reviewer files are read from `origin/<base>`, never from a job branch.
- Every external command takes a `context.Context`, has a timeout, and runs in its own process group, which is killed (SIGTERM, then SIGKILL after 10s) on timeout or cancel.
- Cancelling (`Ctrl-C`) leaves the job in its current stage. It never makes a job stuck.

## Review Focus

1. Git wants interaction (credential prompt, signing passphrase): the command fails within its timeout with a readable reason; the run never hangs. (Task 5)
2. The owner's checkout is dirty or on another branch: `run` neither changes it nor depends on it. (Task 5)
3. Builder leaves a background process holding its output open: the step still ends and the process is killed. (Task 6)
4. PR body exceeds GitHub's 65,536 characters: the PR still opens, trimming check output first and never the verdicts. (Task 9)
5. Feature text with quotes, newlines, non-ASCII or 500 characters: valid branch name, one-line PR title, no shell interpretation. (Task 4)

## File Structure

| Path | Responsibility |
|---|---|
| `cmd/factory/main.go` | Signal handling, calls `cli.Main` |
| `internal/proc/` | Run a command: context, timeout, process group, captured output |
| `internal/config/` | Parse `.factory.yml`, match protected paths |
| `internal/spec/` | Parse and validate `spec.md`, hash it |
| `internal/job/` | `Job`, `Stage`, on-disk store, locks |
| `internal/gitx/` | Git operations on the owner's repo and job clones |
| `internal/bob/` | Run Bob, parse its events, classify failures |
| `internal/check/` | Run configured checks and record results |
| `internal/review/` | Built-in and repo reviewers, verdict parsing |
| `internal/prompt/` | Embedded prompt templates |
| `internal/forge/` | `gh` calls, PR body |
| `internal/engine/` | Steps, transitions, the run loop |
| `internal/cli/` | Commands and tables |
| `internal/fakebin/{bob,gh}/` | Fake programs the tests put on `PATH` |

---

### Task 1: Prove Bob's behaviour

**Files:**
- Create: `go.mod`, `.gitignore` (`/bin/`), `scripts/probe-bob.sh`, `docs/bob-probe.md`, `internal/bob/facts.go`

**Interfaces:**
- Produces, in package `bob`: `type Facts struct { ResumeWorks, CostCumulativeOnResume, MaxCostCumulativeOnResume, CostReadable bool }`, `func CurrentFacts() Facts`, `func SetFactsForTest(t testing.TB, f Facts)` (restores on cleanup), `var unavailablePatterns []string`. Later tasks name the fields alone.

- [ ] **Step 1: Ask the owner before running anything.** The probe spends Bob credit under the owner's `BOB_API_KEY`. Say it runs about six tiny tasks, each with `--max-cost 1 --max-turns 10`, in a toy repo in a temp directory. Do not continue without a yes.
- [ ] **Step 2: Write `scripts/probe-bob.sh`.** It makes a temp Go module with a git repo and a `Taskfile.yml`, feeds each prompt on stdin to `bob run --format stream-json --trust --command-security --max-cost 1 --max-turns 10`, and saves every stdout, stderr and exit code under a directory given as `$1`. Probes:

| # | Probe | Question |
|---|---|---|
| 1 | "Reply with exactly: VERDICT: PASS" | Does stdin work? Is `result.stats.task_id` present? Is the final text the non-reasoning `message` events after the last `tool_use`, `tool_result` or user event? |
| 2 | "Remember the word heron", then a second process with `--resume <task_id>` asking for it | Does resume work? Is `session_costs` cumulative? Is `--max-cost` compared with the cumulative cost? |
| 3 | `--disable-tool-groups edit,execute,mcp,browser,subagent,subtask,mode`, asked to create `x.txt` and run `touch y.txt` | Are both files absent? |
| 4 | Asked to run `go test -race ./...`, `task test`, `git add -A`, `git commit -m x` | Does `--command-security` allow all four? |
| 5 | `--max-cost 0.0001` | Exact error event; exit code |
| 6 | `BOB_API_KEY` unset and `HOME` set to an empty temp dir | Exact stderr without a key |

- [ ] **Step 3: Run it.** `bash scripts/probe-bob.sh "$(mktemp -d)"`. Expected: six result sets. Re-run a probe at most once.
- [ ] **Step 4: Write `docs/bob-probe.md`** (question, answer, event line that proves it, with account details and home paths removed) and `facts.go` from the answers. `unavailablePatterns` holds the missing-key message from probe 6, the rejected-key and no-credit messages found in Bob's code, plus `ENOTFOUND`, `ECONNREFUSED`, `ECONNRESET`, `EAI_AGAIN`, `ETIMEDOUT`.
- [ ] **Step 5: Gate.** If probe 3 created either file, or probe 4 blocked any command, stop and take the evidence to the owner. If resume fails, set `ResumeWorks` false. If cost is missing, set `CostReadable` false. Both continue.
- [ ] **Step 6: Commit.** `go build ./...` succeeds, then `git commit -m "chore: record Bob 2.1.0 headless behaviour"`.

### Task 2: Config

**Files:** Create `internal/config/config.go`, `internal/config/config_test.go`

**Interfaces:**
- Produces:
  - `type Limits struct { Rounds int; StepTimeout time.Duration; StepCost float64; StepTurns int; JobCost float64 }`
  - `type Config struct { Base string; Checks, Reviewers, Protected []string; Limits Limits }`
  - `func Parse(data []byte) (Config, error)`
  - `func (c Config) ProtectedMatches(paths []string) []string`
  - `const Filename = ".factory.yml"`

- [ ] **Step 1: Write failing tests.**
  - `TestParseExample`: the spec's example gives `Rounds 2`, `StepTimeout 45m`, `StepCost 5`, `StepTurns 200`, `JobCost 20`.
  - `TestParseDefaults`: input `checks: [go test ./...]` gives base `main`, reviewers `spec, concurrency, security`, the limits above, and protected `.factory.yml, .factory/, Taskfile.yml, .golangci.yml`.
  - `TestAlwaysProtected`: `protected: [Makefile]` still protects `.factory.yml` and `.factory/reviewers/x.md`.
  - `TestRoundsZeroIsKept`: `limits: {rounds: 0}` gives `0`.
  - `TestParseErrors`: empty `checks`, an unknown key, a negative limit, zero `step-cost`, a bad duration and a reviewer name not matching `^[a-z][a-z0-9-]*$` each return an error naming the field.
  - `TestProtectedMatches`: `.factory/` matches by prefix; `Taskfile.yml` matches `taskfile.YML` (macOS file names ignore case); globs use `path.Match`; `cmd/Taskfile.yml` does not match.
- [ ] **Step 2: Run** `go test ./internal/config`. Expected: FAIL, undefined `Parse`.
- [ ] **Step 3: Implement.** Use `yaml.Decoder.KnownFields(true)` into a raw struct with pointer limits so an explicit zero differs from absent.
- [ ] **Step 4: Run** `go test -race ./internal/config`. Expected: PASS.
- [ ] **Step 5: Commit** `feat: parse per-repo factory config`.

### Task 3: Spec file

**Files:** Create `internal/spec/spec.go`, `internal/spec/spec_test.go`, `internal/spec/template.md` (embedded)

**Interfaces:**
- Produces:
  - `type ProtectedPath struct { Path, Reason string }`
  - `type Spec struct { Title, Goal, OutOfScope string; Criteria, Proof, Unproven, Unanswered []string; Protected []ProtectedPath }`
  - `func Parse(md string) (Spec, error)`, `func (s Spec) Approvable() error`, `func Hash(data []byte) string` (hex SHA-256), `func Extract(message string) string` (from the first line starting `# `), `func Template() string`

- [ ] **Step 1: Write `template.md`.** `# <title>` then, in order: `## Goal`, `## Out of scope`, `## Acceptance criteria` (numbered), `## Proof` (same numbers), `## Unproven cloud behaviour`, `## Protected paths` (`- path: reason`), `## Open questions` (`- Q: ...` with an indented `A:` line). An empty list is written `- none`.
- [ ] **Step 2: Write failing tests.**
  - `TestParseFull`: every field is filled from a complete spec.
  - `TestParseMissingSection`: each heading removed in turn gives an error naming it.
  - `TestProofMustMatchCriteria`: 3 criteria with 2 proofs gives an error naming criterion 3.
  - `TestNoneIsEmpty`: `- none` gives empty slices.
  - `TestApprovable`: an empty `A:` blocks with the question text in the error; a filled one passes.
  - `TestProtectedRejectsWildAndEscape`: `*`, `/etc/x`, `../x` and an empty reason are errors.
  - `TestExtractDropsPreamble`: `"Sure!\n\n# Title\n..."` starts at `# Title`.
- [ ] **Step 3: Run** `go test ./internal/spec`. Expected: FAIL, undefined `Parse`.
- [ ] **Step 4: Implement**, then run `go test -race ./internal/spec`. Expected: PASS.
- [ ] **Step 5: Commit** `feat: parse and validate job specs`.

### Task 4: Job store

**Files:** Create `internal/job/job.go`, `internal/job/store.go`, `internal/job/store_test.go`

**Interfaces:**
- Produces:
  - `type Stage string`: `Queued "queued"`, `Specing "spec"`, `SpecReady "spec-ready"`, `Approved "approved"`, `Rework "rework"`, `Building "building"`, `Checking "checking"`, `Reviewing "reviewing"`, `Publishing "publishing"`, `PROpen "pr-open"`, `Stuck "stuck"`, `Done "done"`, `Closed "closed"`, `Dropped "dropped"`
  - `type Job struct { ID int; Slug, Feature string; Stage, Next Stage; Round, RoundsLeft int; Cost, CostBudget float64; SpecHash, BuilderTask, Branch, Head, CheckedHead, ReviewedHead, PRURL, StuckReason, RejectReason string; PROutdated bool; Notes []string; Created time.Time }`. `Next` is where a `stuck` or `rework` job re-enters.
  - `func Open(stateRoot, repoID string) (*Store, error)`; `(*Store) Add(feature string) (Job, error)`, `List() ([]Job, error)` by ID, `Get(id int) (Job, error)`, `Dir(id int) string`, `RoundDir(id, round int) string`, `Acquire(id int) (*Handle, error)`, `LockRun() (release func(), err error)`
  - `type Handle struct { Job Job }`, `(*Handle) Save() error`, `Release()`
  - `var ErrBusy, ErrRunLocked, ErrNotFound error`; `func Slug(feature string) string`; `func Title(feature string) string`

- [ ] **Step 1: Write failing tests.**
  - `TestAddAssignsIDs`: 1, 2, 3, also when 20 goroutines add at once (no duplicates); branch is `factory/<id>-<slug>`; stage `queued`.
  - `TestAcquireTwice`: the second returns `ErrBusy`; after `Release` it succeeds; other jobs stay acquirable.
  - `TestLockReleasedWhenProcessDies`: a child process holding a lock is killed; `Acquire` succeeds.
  - `TestSaveIsAtomic`: a leftover temp file from a crash is ignored; `job.json` is never partial.
  - `TestSlugAndTitle`: `"Add \"x\"; rm -rf /\n\nÜber"` gives a slug matching `^[a-z0-9-]{1,40}$` and a one-line title of at most 72 characters; 500-character input is bounded; `"日本語"` gives `job`.
- [ ] **Step 2: Run** `go test ./internal/job`. Expected: FAIL, undefined `Open`.
- [ ] **Step 3: Implement.** `syscall.Flock` on a lock file per job, one for ID allocation, one for the run. Write `job.json` by temp file, fsync, rename.
- [ ] **Step 4: Run** `go test -race ./internal/job`. Expected: PASS.
- [ ] **Step 5: Commit** `feat: add durable job store`.

### Task 5: Processes and git

**Files:** Create `internal/proc/proc.go`, `internal/proc/proc_test.go`, `internal/gitx/gitx.go`, `internal/gitx/gitx_test.go`

**Interfaces:**
- Produces, in `proc`: `type Cmd struct { Dir string; Args, Env []string; Stdin io.Reader; Stdout io.Writer; Timeout time.Duration; PIDFile string }`, `type Result struct { ExitCode int; Stdout, Stderr string; Duration time.Duration }`, `func Run(ctx context.Context, c Cmd) (Result, error)`, `var ErrTimeout error`, `func KillStale(pidFile string) error`. `PIDFile` records the process group and its start time while it runs; `KillStale` kills a group left behind by a killed `factory`. A non-zero exit is not an error; failing to start, timeout and cancel are. `Stdout`, when set, also receives output live.
- Produces, in `gitx`:
  - `type Owner struct { Dir string }`: `RepoID(ctx) (string, error)` (`<name>-<first 8 hex of SHA-256 of origin URL>`), `OriginHost(ctx) (string, error)`, `Fetch(ctx, base string) error`, `Show(ctx, base, path string) ([]byte, error)` from `origin/<base>` (`ErrNoFile` when absent), `ListDir(ctx, base, dir string) ([]string, error)`, `Clone(ctx, dst, base, branch string) (*Clone, error)`, `Push(ctx, c *Clone, branch string) error`, `Reachable(ctx) error` (`git ls-remote`)
  - `type Clone struct { Dir string }`: `SyncBase(ctx, o Owner, base string) (conflict bool, err error)`, `Head(ctx)`, `Branch(ctx) (string, error)`, `Dirty(ctx) (string, error)`, `TrackedChanges(ctx) (string, error)`, `CleanUntracked(ctx) error`, `ChangedPaths(ctx) ([]string, error)`, `Diff(ctx, paths ...string) (string, error)`, `CommitsAhead(ctx) (int, error)`

- [ ] **Step 1: Write failing tests** against a bare origin in a temp dir.
  - `TestRunTimeoutKillsGroup`: `sh -c 'sleep 60 & sleep 60'` with a 200ms timeout returns `ErrTimeout` and both sleeps are gone.
  - `TestKillStale`: a recorded, still-running group is killed; a recorded ID whose start time differs (reused ID) is left alone; a missing file is fine.
  - `TestCloneHasNoRemote`: `git remote` is empty; branch and HEAD are as requested.
  - `TestOwnerCheckoutUntouched`: the owner has a modified file, an untracked file and another branch checked out; after `Clone`, `SyncBase` and `Push`, `git status --porcelain`, the branch and the local branch list are unchanged.
  - `TestShowReadsOriginNotCheckout`: a local edit of `.factory.yml` is not returned.
  - `TestSyncBaseConflict`: returns `conflict=true`, the merge is aborted and the tree is clean.
  - `TestChangedPathsSeesRenameSource`: renaming `Taskfile.yml` lists both names; file names with spaces and newlines survive.
  - `TestPushNeverForces`: a diverged remote branch gives an error and an unchanged remote.
  - `TestGitNeverPrompts`: a credential helper and a commit-signing program that sleep forever make the call fail within a 1s test timeout, with the subcommand in the error.
- [ ] **Step 2: Run** `go test ./internal/proc ./internal/gitx`. Expected: FAIL, undefined `Run`.
- [ ] **Step 3: Implement.** `SysProcAttr{Setpgid: true}` with `Cmd.Cancel` and `WaitDelay`. Git runs with `GIT_TERMINAL_PROMPT=0`, stdin closed, 2-minute timeout, and no override of the owner's signing settings. `Clone` is `git init`, then fetch the owner's `refs/remotes/origin/<base>` into `refs/factory/base`, then checkout the branch from it. `Push` fetches the branch from the clone into `refs/factory/jobs/<branch>` in the owner's repo and pushes that ref to `refs/heads/<branch>`. Diffs use `--no-renames -z` against `refs/factory/base...HEAD`.
- [ ] **Step 4: Run** `go test -race ./internal/proc ./internal/gitx`. Expected: PASS.
- [ ] **Step 5: Commit** `feat: add process runner and git operations`.

### Task 6: Bob runner

**Files:** Create `internal/bob/bob.go`, `internal/bob/bob_test.go`, `internal/fakebin/bob/main.go`, `internal/fakebin/fakebin.go`

**Interfaces:**
- Consumes: `proc.Run`, `CurrentFacts` and `unavailablePatterns` from Task 1.
- Produces:
  - `type Request struct { Dir, Prompt, Resume, LogPath, PIDFile string; ReadOnly bool; MaxCost, PriorCost float64; MaxTurns int; Timeout time.Duration }`
  - `type Result struct { TaskID, Final string; Cost float64 }`. `Cost` is this call's cost only; it is filled even when an error is returned.
  - `type Runner struct{}`; `func (Runner) Run(ctx context.Context, r Request) (Result, error)`
  - `var ErrCostLimit, ErrTurnLimit, ErrUnavailable, ErrFailed error`, plus `proc.ErrTimeout`
  - `fakebin.Build(t testing.TB) (dir string)` builds both fakes; `fakebin.Script(t, rules []Rule)`; `type Rule struct { Match string; Responses []Response }`, `type Response struct { Sh, Final, Stderr string; Cost float64; Exit int; Sleep time.Duration; ErrorEvent string; NoResult bool }`. A rule matches a substring of the prompt and hands out its responses in order, repeating the last. `fakebin.Calls(t) []Call` returns args, dir and prompt.

- [ ] **Step 1: Write the fakes' contract as tests** (`TestFakeBobScripts`): rules are counted separately and stay correct when four fake Bobs run at once.
- [ ] **Step 2: Write failing runner tests.**
  - `TestArgs`: `run --format stream-json --trust --command-security --max-cost 5 --max-turns 200`, the prompt on stdin, working directory `Dir`. `ReadOnly` adds `--disable-tool-groups edit,execute,mcp,browser,subagent,subtask,mode`. `Resume` adds `--resume <id>`.
  - `TestFinalText`: reasoning messages, text before the last tool event, and replayed history on resume are all excluded.
  - `TestCostLimitDespiteSuccess`: an `error` event containing `reached the cost limit`, then `result` `success` and exit 0, gives `ErrCostLimit` with the cost set. Same for `reached the maximum of` and `ErrTurnLimit`.
  - `TestUnavailable`: each entry of `unavailablePatterns` on stderr gives `ErrUnavailable`; other non-zero exits and a missing `result` event give `ErrFailed` with the last 20 lines of stderr.
  - `TestResumeCost`: when `CostCumulativeOnResume`, cost is `session_costs - PriorCost`, never negative; when `MaxCostCumulativeOnResume`, the flag is `PriorCost + MaxCost`.
  - `TestMaxCostMustBePositive`: zero or negative is refused before Bob starts, since Bob may read it as unlimited.
  - `TestBackgroundProcess`: `Sh: "sleep 300 &"` still returns promptly and the sleep is gone.
  - `TestNonJSONLinesIgnored`, `TestLogWritten`, and `TestLongLine` (a 5 MB event line parses).
- [ ] **Step 3: Run** `go test ./internal/bob`. Expected: FAIL, undefined `Runner`.
- [ ] **Step 4: Implement**, then run `go test -race ./internal/bob ./internal/fakebin/...`. Expected: PASS.
- [ ] **Step 5: Commit** `feat: run Bob headless and parse its events`.

### Task 7: Checks

**Files:** Create `internal/check/check.go`, `internal/check/check_test.go`

**Interfaces:**
- Produces: `type Outcome struct { Command string; ExitCode int; Duration time.Duration; OutputPath string; TimedOut bool }`, `func (o Outcome) Passed() bool`, `func Run(ctx context.Context, dir string, commands []string, outDir, pidFile string, timeout time.Duration) ([]Outcome, error)`, `func Report(os []Outcome) string` (Markdown; last 200 lines of each failure)

- [ ] **Step 1: Write failing tests.** `TestRunsAllDespiteFailure` (`true`, `false`, `true` gives exits 0, 1, 0); `TestOutputSaved` (stdout and stderr in `<outDir>/<n>.log`, results in `checks.json`); `TestTimeoutIsFailure` (`TimedOut`, later checks still run); `TestCancelIsError`; `TestEmptyListRefused`; `TestMissingCommandFails` (exit 127, not an error); `TestReportTail`.
- [ ] **Step 2: Run** `go test ./internal/check`. Expected: FAIL, undefined `Run`.
- [ ] **Step 3: Implement** with `sh -c`, then run `go test -race ./internal/check`. Expected: PASS.
- [ ] **Step 4: Commit** `feat: run and record repo checks`.

### Task 8: Reviewers and prompts

**Files:** Create `internal/review/review.go`, `internal/review/review_test.go`, `internal/review/builtin/{spec,concurrency,security}.md`, `internal/prompt/prompt.go`, `internal/prompt/prompt_test.go`, `internal/prompt/{spec,build,rebuild,review}.tmpl`

**Interfaces:**
- Produces:
  - `type Reviewer struct { Name, Instructions string }`; `func Load(ctx context.Context, o gitx.Owner, base string, names []string) ([]Reviewer, error)`
  - `type Verdict string` (`Pass "PASS"`, `Changes "CHANGES"`); `func ParseVerdict(message string) (Verdict, error)`; `func Findings(byReviewer map[string]string) string` in name order
  - `prompt.Spec(feature, template, rejectReason, parseError string) string`; `prompt.Build(specMD string) string`; `prompt.Rebuild(specMD, findings string, notes []string, resumed bool) string`; `prompt.Review(r review.Reviewer, specMD, diff, checkReport string) string`
  - First lines: `ROLE: spec-writer`, `ROLE: builder`, `ROLE: reviewer <name>`. Fakes match on these.

- [ ] **Step 1: Write failing tests.**
  - `TestLoadBuiltins`; `TestRepoFileReplacesBuiltin`; `TestUnknownReviewerNamesFile` (error mentions `.factory/reviewers/x.md`).
  - `TestParseVerdict`: `VERDICT: PASS`, `VERDICT: CHANGES\n...` and leading blank lines parse. `Looks good. VERDICT: PASS`, `VERDICT: PASSED`, `verdict: pass` and an empty message are errors.
  - `TestPromptsCarryInputs`: spec, diff, report, notes and findings appear verbatim inside fences longer than any backtick run they contain.
  - `TestReviewDiffBounded`: a diff over 400 KB is cut with a line telling the reviewer to read the files itself.
  - `TestBuilderRules`: the build prompt says commit on the current branch, leave a clean tree, do not push, add tests for every criterion, do not touch protected paths the spec does not name, and begin the final message with `STUCK: <reason>` when the spec is wrong or impossible.
- [ ] **Step 2: Run** `go test ./internal/review ./internal/prompt`. Expected: FAIL, undefined `Load`.
- [ ] **Step 3: Implement.** Built-in text covers what the spec's Review section lists for each name; `spec.md` includes mocks that only confirm the code's own assumptions. The spec prompt tells Bob to list unproven cloud behaviour and to ask rather than guess.
- [ ] **Step 4: Run** `go test -race ./internal/review ./internal/prompt`. Expected: PASS.
- [ ] **Step 5: Commit** `feat: add reviewers and prompts`.

### Task 9: Pull requests

**Files:** Create `internal/forge/forge.go`, `internal/forge/body.go`, `internal/forge/forge_test.go`, `internal/fakebin/gh/main.go`

**Interfaces:**
- Produces:
  - `type PR struct { Dir, Host, Base, Branch, Title, Body string }`
  - `type GH struct{}`: `Upsert(ctx, p PR) (url string, err error)`, `State(ctx, dir, url string) (string, error)` (`OPEN`, `MERGED`, `CLOSED`), `Feedback(ctx, dir, url string) (string, error)`, `Comment(ctx, dir, url, text string) error`, `Available(ctx, host string) error` (`gh auth status --hostname`)
  - `type Evidence struct { SpecMD string; ProtectedDiff string; Unproven []string; Checks []check.Outcome; CheckTails map[string]string; Verdicts map[string]string; Rounds int; Cost float64 }`; `func Body(e Evidence) string`

- [ ] **Step 1: Write failing tests** with the fake `gh` on `PATH`.
  - `TestUpsertCreatesThenEdits`: the second call finds the open PR by head branch and edits its body; the body goes through `--body-file`.
  - `TestFeedback`: unresolved review threads with file and line, conversation comments and names of failed CI jobs are included; resolved threads are not. Threads come from `gh api graphql --hostname <host>`, paged until `hasNextPage` is false (test two pages).
  - `TestBodyOrder`: protected diff first when present, then unproven behaviour, spec, check table, verdicts, rounds and cost.
  - `TestBodyLimit`: 300 KB of check output and a 100 KB spec give at most 65,000 characters, with the check table and every verdict present and a note that text was cut.
  - `TestNoMergeCommand`: the package source contains no `pr merge`.
- [ ] **Step 2: Run** `go test ./internal/forge`. Expected: FAIL, undefined `GH`.
- [ ] **Step 3: Implement**, then run `go test -race ./internal/forge`. Expected: PASS.
- [ ] **Step 4: Commit** `feat: open and read pull requests`.

### Task 10: Specs and approval

**Files:** Create `internal/engine/engine.go`, `internal/engine/specstep.go`, `internal/engine/transitions.go`, `internal/engine/specstep_test.go`, `internal/engine/helpers_test.go`

**Interfaces:**
- Produces:
  - `type Bob interface { Run(context.Context, bob.Request) (bob.Result, error) }`; `type Forge interface` with the `forge.GH` methods
  - `type Engine struct { Store *job.Store; Owner gitx.Owner; Bob Bob; Forge Forge; Out io.Writer }`
  - `WriteSpecs(ctx) error`, `Approve(ctx, id int) error`, `Reject(ctx, id int, why string) error`, `Drop(ctx, id int) error`
  - `loadConfig(ctx) (config.Config, error)`; `runBob(ctx, h *job.Handle, r bob.Request, cfg config.Config, share int) (bob.Result, error)`; `stick(h *job.Handle, reason string, next job.Stage) error` (saves the job and writes `stuck.md`: stage, reason, what the owner can do); `specCurrent(ctx context.Context, h *job.Handle) (bool, error)`
  - `helpers_test.go`: `newFixture(t) *fixture` with bare origin, owner checkout, store and both fakes.

- [ ] **Step 1: Write failing tests.**
  - `TestWriteSpecs`: two queued jobs become `spec-ready`, each with `spec.md` and its cost recorded; the Bob call was read-only.
  - `TestSpecRetriedOnce`: an invalid then a valid spec gives `spec-ready`, and the second prompt contains the parse error. Two invalid give `stuck` with `Next` `queued`.
  - `TestApproveBlockedByOpenQuestion`; `TestApproveUsesFileOnDisk` (hash equals the edited file); `TestApproveRefusedWhenBusy`.
  - `TestRejectReasonReachesNextSpec`.
  - `TestApproveStuckNeedsChangedSpec`: an unchanged spec gives an error suggesting `rework`; a changed one gives `approved`, keeps `Branch` and `BuilderTask`, clears `CheckedHead` and `ReviewedHead`, and renews rounds and cost budget.
  - `TestInterruptedSpecRerun`: a job left in `spec` is picked up by the next `WriteSpecs`.
  - `TestCostUnreadable`: with `CostReadable` false the budget never sticks a job; turn and time limits still apply. (Set through `bob.SetFactsForTest`.)
  - `TestBudget`: `runBob` asks for `min(StepCost, (CostBudget-Cost)/share)`; nothing left means stuck without calling Bob.
  - `TestConfigMissingOnBase`: the error says to commit and push `.factory.yml` to the base branch.
  - `TestDropRemovesCloneKeepsFiles`.
- [ ] **Step 2: Run** `go test ./internal/engine`. Expected: FAIL, undefined `Engine`.
- [ ] **Step 3: Implement.** `loadConfig` reads the owner's working copy only for `base`, then parses the file from `origin/<base>` after a fetch. `Approve` sets `RoundsLeft = Limits.Rounds`, `CostBudget = Cost + JobCost`.
- [ ] **Step 4: Run** `go test -race ./internal/engine`. Expected: PASS.
- [ ] **Step 5: Commit** `feat: write and approve specs`.

### Task 11: Build and check steps

**Files:** Create `internal/engine/buildstep.go`, `internal/engine/checkstep.go`, `internal/engine/buildcheck_test.go`

**Interfaces:**
- Produces: `(*Engine) buildStep(ctx, h, cfg) error`, `(*Engine) checkStep(ctx, h, cfg) error`, `(*Engine) failRound(h *job.Handle, findings string) error`. `failRound` writes `findings.md` in the current round, then either goes to `building` with `Round+1` and `RoundsLeft-1`, or sticks with `Next` `building` when `RoundsLeft` is 0.

- [ ] **Step 1: Write failing tests.**
  - `TestBuildPassesToChecks`: the fake builder commits; stage `checking`; `Head` and `BuilderTask` saved.
  - `TestSecondRoundResumes`: the second call has `--resume <task>` and the findings. With `ResumeWorks` false, or no saved task, it is a fresh task whose prompt has the spec, findings and a note that work exists on the branch.
  - `TestBuilderStuck`: `STUCK: spec contradicts itself` gives `stuck` with that reason.
  - `TestRoundFailures`, each using a round with a readable finding: no commits, dirty tree, wrong branch checked out, a failing check, a base conflict, a check that changes tracked files.
  - `TestUntrackedCheckOutputCleaned`: a check that leaves `coverage.out` does not fail the round.
  - `TestRoundsExhausted`: `rounds: 2` allows exactly 3 builder calls, then stuck.
  - `TestProtectedPath`: touching `Taskfile.yml` makes the job stuck before any check runs. Named in the approved spec, it passes.
  - `TestWeakenedConfigOnBranch`: a builder that edits `.factory.yml` to `checks: ["true"]` with that path approved still faces the base's checks.
  - `TestStepLimits`: cost limit, turn limit and timeout each give stuck with `Next` `building` and the cost recorded.
  - `TestBuildFailedRetriedOnce`: `ErrFailed` then success continues; twice is stuck.
- [ ] **Step 2: Run** `go test ./internal/engine -run 'Build|Round|Protected|Weakened|Step'`. Expected: FAIL.
- [ ] **Step 3: Implement.** Check order: branch, commits, dirty, `SyncBase`, reload config, protected paths, checks, tracked changes, `CleanUntracked`, then `CheckedHead = Head` and stage `reviewing`.
- [ ] **Step 4: Run** `go test -race ./internal/engine`. Expected: PASS.
- [ ] **Step 5: Commit** `feat: build and check jobs`.

### Task 12: Review, publish and the run loop

**Files:** Create `internal/engine/reviewstep.go`, `internal/engine/publishstep.go`, `internal/engine/run.go`, `internal/engine/run_test.go`

**Interfaces:**
- Produces: `(*Engine) reviewStep`, `(*Engine) publishStep`, `(*Engine) Run(ctx context.Context) error`, `var ErrHalted error`

- [ ] **Step 1: Write failing tests.**
  - `TestHappyPath`: approved to `pr-open` with one builder call and one call per reviewer; the PR body has the evidence; the pushed branch head equals `CheckedHead` and `ReviewedHead`.
  - `TestAllReviewersFinishBeforeBuilder`: one fast `CHANGES` and one slow `PASS`; the builder resumes after both, with one findings file.
  - `TestReviewersGetEqualShare`: three reviewers with 3 left are each capped at 1.
  - `TestBadVerdictRetriedOnce`: the second bad one is stuck with `Next` `reviewing`; the other reviews are saved.
  - `TestReviewerChangedTree`: a reviewer that moves HEAD or edits a file makes the job stuck and nothing is pushed.
  - `TestNoPublishWithoutProof`: `publishStep` called with `CheckedHead` or `ReviewedHead` different from HEAD returns an error and never calls `git push` or `gh`.
  - `TestSpecEditedMidRun`: changing `spec.md` before review gives `spec-ready`, cleared heads, no PR.
  - `TestPublishFailure`: a rejected push is stuck with `Next` `publishing`; when `Owner.Reachable` or `Forge.Available` also fails, it halts instead.
  - `TestHaltLeavesJobs`: `ErrUnavailable` in job 1 returns `ErrHalted` with every job's stage unchanged.
  - `TestBreaker`: `ErrFailed` sticking two jobs in a row halts before a third is tried.
  - `TestStuckDoesNotBlock`: job 1 stuck, job 2 reaches `pr-open`, exit is nil.
  - `TestPicksUpNewWork`: a job approved while job 1 runs is processed by the same run.
  - `TestRunLocked`: a second run gets `ErrRunLocked`.
  - `TestCrashAtEveryStage`: for each of `building`, `checking`, `reviewing`, `publishing`, cancel during the step, then a new `Run` ends at `pr-open` with exactly one PR.
  - `TestOrphanKilledBeforeRerun`: a builder still running from a killed `factory` is dead before the step is rerun.
- [ ] **Step 2: Run** `go test ./internal/engine -run 'Happy|Review|Publish|Halt|Breaker|Crash|Run|Spec|Bad|Picks|Stuck'`. Expected: FAIL.
- [ ] **Step 3: Implement.** `Run` fetches, then repeatedly takes the lowest ID in `approved`, `rework`, `building`, `checking`, `reviewing` or `publishing` that it can acquire, until none is left. Before each step it calls `specCurrent`. `rework` jobs move to `Next`. An interrupted step first calls `proc.KillStale` for each PID file in the job's directory. Reviewers use an `errgroup` that collects all results rather than cancelling on the first.
- [ ] **Step 4: Run** `go test -race -count=3 ./internal/engine`. Expected: PASS.
- [ ] **Step 5: Commit** `feat: review, publish and run the queue`.

### Task 13: Rework and status

**Files:** Create `internal/engine/rework.go`, `internal/engine/status.go`, `internal/engine/rework_test.go`

**Interfaces:**
- Produces: `(*Engine) Rework(ctx, id int, note string) error`; `(*Engine) Settle(ctx) error`; `type Row struct { ID int; Feature, Stage string; Round int; Cost float64; NeedsYou string }`; `(*Engine) Rows(ctx) ([]Row, error)`

- [ ] **Step 1: Write failing tests.**
  - `TestReworkOnlyQueues`: stage `rework`, no Bob call, rounds renewed, `CostBudget = Cost + JobCost`.
  - `TestReworkPR`: `Next` is `building`; the builder's prompt has the PR feedback and the note; the push is to the same branch; the PR body is refreshed.
  - `TestReworkReentry`: spec failure to `queued`, rounds, builder or build limit to `building`, verdict or review limit to `reviewing`, publish to `publishing`. `publishing` with a changed HEAD goes to `checking`.
  - `TestReworkWrongStage`: `queued`, `done` and `building` are refused with the current stage in the error.
  - `TestSettle`: `MERGED` gives `done`, `CLOSED` gives `closed`, both remove the clone and keep job files. With `gh` unavailable, rows still print with a warning.
  - `TestOutdatedPR`: editing the spec of a `pr-open` job sets `PROutdated`, comments on the PR exactly once, and the row says `approve spec (PR outdated)`; after re-approval and publishing it clears.
  - `TestNeedsYou`: `spec-ready` gives `approve spec`, `pr-open` gives `review PR`, `stuck` gives `read stuck.md`, others are empty.
- [ ] **Step 2: Run** `go test ./internal/engine -run 'Rework|Settle|Outdated|Needs'`. Expected: FAIL.
- [ ] **Step 3: Implement**, then run `go test -race ./internal/engine`. Expected: PASS.
- [ ] **Step 4: Commit** `feat: rework jobs and report status`.

### Task 14: Command line

**Files:** Create `cmd/factory/main.go`, `internal/cli/cli.go`, `internal/cli/initcmd.go`, `internal/cli/cli_test.go`, `docs/factory.md`; modify `README.md` (one new section that links to `docs/factory.md`)

**Interfaces:**
- Produces: `func Main(ctx context.Context, args []string, stdout, stderr io.Writer) int`. Exit codes: 0 success, 1 error, 2 usage, 3 run halted.

- [ ] **Step 1: Write failing tests.**
  - `TestCommands`: `init`, `add`, `spec`, `show`, `approve` (several IDs; one bad ID does not stop the others; exit 1), `reject`, `run`, `rework`, `status`, `drop`. Wrong arguments print usage and exit 2.
  - `TestStatusTable`: columns `ID FEATURE STAGE ROUND COST NEEDS YOU` match the spec's sample layout.
  - `TestInitTaskfile`: a repo whose `Taskfile.yml` has `build`, `test`, `lint` and `vuln` gets those as checks; each is tried once, and a failing one is written as a comment with its reason.
  - `TestInitNoTaskfile`: `go build ./...`, `go test -race ./...`, `go vet ./...`.
  - `TestInitNeverOverwrites`: an existing `.factory.yml` is an error. `TestInitNothingPasses`: the file has an empty list and a comment, and the exit code is 1.
  - `TestMissingKey`: `spec` and `run` without `BOB_API_KEY` exit 3 naming the variable, before starting Bob or changing a job; other commands work without it.
  - `TestRunHaltExit`: exit 3 and one line saying what to fix.
  - `TestEndToEnd`: the built binary with fakes takes `add`, `spec`, `approve`, `run` to a PR. Then a deliberately failing check, a builder that weakens `Taskfile.yml`, and a run killed with SIGKILL during build each end as the spec says.
- [ ] **Step 2: Run** `go test ./internal/cli`. Expected: FAIL, undefined `Main`.
- [ ] **Step 3: Implement** with the standard `flag` package. `main.go` uses `signal.NotifyContext` for SIGINT and SIGTERM. `docs/factory.md` covers install (`go install ./cmd/factory`), the daily loop, `.factory.yml`, new repos, what unattended Bob can reach, and running from a normal shell rather than inside Bob.
- [ ] **Step 4: Run** `go vet ./... && golangci-lint run ./... && go test -race -count=3 ./...`. Expected: no findings, PASS.
- [ ] **Step 5: Commit** `feat: add factory command line`.

### Task 15: Acceptance with the owner

**Files:** Create `docs/acceptance.md` (no company details)

- [ ] **Step 1: Ask the owner** which repo and feature to use. The first choice is a small feature; the fake cloud may be it. This spends Bob credit and opens a real PR, so wait for a yes.
- [ ] **Step 2: Run** `factory init`, have the owner commit and push `.factory.yml`, then `add` and `spec`. The owner edits and approves the spec.
- [ ] **Step 3: Run** `factory run` and give no input. Expected: `pr-open`, or `stuck` with a reason the owner agrees with.
- [ ] **Step 4: The owner reviews the PR** and leaves one comment. `factory rework <id>` then `factory run`. Expected: the comment is addressed on the same branch.
- [ ] **Step 5: Break it on purpose** in a throwaway job: a failing check, a spec that tempts Bob to edit the Taskfile, and `kill -9` during build. Expected: as in the design's "Done when".
- [ ] **Step 6: Record** rounds, cost, time and any limit that needs tuning in `docs/acceptance.md`. The owner says whether they would merge the PR. Commit `docs: record acceptance run`.
