# Parallel Tasks and Wrap-up (Managed Tasks, Plan 4 of 4) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** One `factory run` works on up to `limits.tasks` jobs at once, and what plan 3 left open is closed.

**Architecture:** `Run` becomes a scheduler. It hands the oldest free job to a free slot, one step at a time, each step in a goroutine. All decisions about the run (which job is next, when to halt, the count of Bob's failures) stay in the scheduler's own goroutine. The job's file lock already keeps two steps of one job apart. A second file lock, for the owner's repository, keeps two git writes there apart, between the jobs of a run and between factory processes.

**Tech Stack:** Go 1.26, the standard library, the existing `internal/{engine,gitx,job,config,decide,tui,cli}` packages, and `internal/fakegw` for tests. No new dependencies.

**Spec:** `docs/superpowers/specs/2026-12-15-managed-tasks-design.md`: the sections "Parallel tasks", "Config" (`limits.tasks`), "Progress and stopping" (tokens per task and per worker), "Worker clones" and "Breaking changes" (the docs).

## Global Constraints

- **No users, so no back-compat.** Job state, file layout and config may change freely. The spec's `legacy` job listing is not built.
- **`limits.tasks`** has the default `3` and must be at least 1. It is how many jobs one `run` works on at once. It is read when the run starts.
- **One `run` per repo.** The run lock stays. Jobs are picked oldest first, as now. A stuck job frees its slot.
- **What is not a job's fault halts the whole run** (no key or credit, no network, an expired `gh` login, a local disk failure), and every running job stops where it is: not stuck, and the next `run` goes on with it.
- **No token budgets.** Tokens are counted and shown, per task and per worker. Nothing acts on them.
- **The owner's repository.** The factory never writes to the owner's working tree, index, branches or worktree list, apart from the temporary worktree of a push, as today. The owner's hooks run only for a push.
- **The trust rule from `internal/engine/engine.go` holds.** The engine runs no git in a worker's clone once it is made. It only fetches from it and removes it.
- **A decision is saved before it is acted on**, and a saved decision is not asked again for the same work.
- **Checks on every task:** `go build ./...`, `golangci-lint run` with 0 issues, `gofmt -l internal cmd` printing nothing, and the full suite `go test ./... -count=1 -timeout 30m`. Tasks 1 and 2 also run their own new tests with `-race`.
- **Style:** comments, messages and docs use plain, short sentences. Commits are `type: summary`, with no attribution lines.
- **Waiting on a background command:** use the tool's completion notification. Never write a `pgrep`, `while` or `until` wait loop: it can match itself and never end.

## Review Focus

1. **Two jobs fetch the base, or push, at the same moment.** Git refuses the second writer of a ref ("cannot lock ref"), which would halt the whole run. Expected: the second waits, and both go on. Pinned in Task 1 (`TestOwnerRepoIsWrittenByOneAtATime`) and Task 2 (`TestJobsRunAtOnce`).
2. **Ctrl-C while several jobs run, or while one waits for another's lock.** Expected: `run` ends promptly with every job where it was, and nothing is left running. Pinned in Task 1 (`TestLockContextEndsWithItsContext`) and Task 2 (`TestCancelStopsEveryJob`).
3. **The key is rejected in one job while others are mid-step.** Expected: the run halts with that reason, no other job is stuck because of it, and the next `run` finishes all of them. Pinned in Task 2 (`TestHaltStopsEveryJob`).
4. **A job is approved while a long step of another is running.** Expected: it starts in a free slot without waiting for that step to end. Pinned in Task 2 (`TestNewWorkStartsInAFreeSlot`).
5. **A gate that has turned green on the base becomes one the job must pass, and it is red on the job's work.** Expected: the job gets its full number of passes to fix it, and is not stalled against a best result from before that gate counted. Pinned in Task 4 (`TestNewMustPassGateStartsTheCountAfresh`).

---

### Task 1: One writer at a time in the owner's repository

**Files:**
- Modify: `internal/job/store.go`, `internal/gitx/gitx.go`, `internal/gitx/checkout.go`, `internal/engine/basegates.go`, `internal/cli/cli.go` (`open`)
- Test: `internal/job/store_test.go`, `internal/gitx/gitx_test.go`, `internal/engine/basegates_test.go`

**Interfaces:**
- Produces:
  - `func (s *Store) LockContext(ctx context.Context, name string) (release func(), err error)`. It replaces `Store.Lock`, with the same name rules. It tries the flock without blocking, and again every 50 ms, until it has it or `ctx` is done. Then it returns `ctx.Err()`.
  - A new field on `gitx.Owner`: `Lock func(ctx context.Context) (release func(), err error)`. Nil means no locking, as in `init` and in tests.
  - `cli.open` sets `owner.Lock` to `store.LockContext(ctx, "owner-repo")`. So do the engine test fixture and its `elsewhere()`.
- What takes the lock:
  - `Owner.Fetch`, `Owner.FetchBranch` (with its `rev-parse`) and `Owner.Forget`, whole.
  - `Checkout.FetchBase`, whole. It reads `origin/<base>` twice and fails if that moved in between, so another job's `Fetch` must not come between the two reads.
  - `Owner.Push`, twice: once for the fetch into `refs/factory/jobs/`, the removal of an old worktree and `worktree add`, and once for removing the worktree at the end. **Not** for `git push` itself: the owner's hooks may take minutes.
- The removal at the end of a push must happen after a cancel too, so it takes the lock with `context.WithoutCancel(ctx)`.
- No function that holds the lock may call one that takes it: a flock is not reentrant. Keep the locked parts in the exported methods, and have them call unexported ones that don't lock.

- [ ] **Step 1: Write the failing tests.**
  - `TestLockContextEndsWithItsContext` (job): with the lock held, `LockContext` with a context that is cancelled after 100 ms returns `context.Canceled` in under 2 s. After the release, a new call gets the lock.
  - `TestOwnerRepoIsWrittenByOneAtATime` (gitx): an `Owner` whose `Lock` is a counting mutex. 8 goroutines each call `Fetch(main)`, `Checkout.FetchBase` on a checkout of their own, and `Push` of a commit to a branch of their own, while the test pushes new commits to origin's `main`. No call fails, no more than one holder is ever counted, and every branch is at origin.
  - `TestPushDoesNotHoldTheLockForTheHooks` (gitx): a pre-push hook waits for a file. While it waits, `Owner.Fetch` returns without an error. Then the test writes the file, and the push succeeds.
  - `TestBaseGatesWaitEndsWithTheRun` (engine): another holder has the `base-gates-<key>` lock. `baseGates` with a cancelled context returns `context.Canceled`.
- [ ] **Step 2: Run them to see them fail.** `go test ./internal/job ./internal/gitx ./internal/engine -run 'LockContext|OneAtATime|DoesNotHoldTheLock|WaitEndsWithTheRun' -count=1`. Expected: they don't compile, or they fail.
- [ ] **Step 3: Implement.** `cachedBaseGates` gets a `ctx` parameter for the lock.
- [ ] **Step 4: Verify.** The same command with `-race`: PASS. Then the checks from Global Constraints.
- [ ] **Step 5: Commit** `feat: one writer at a time in the owner's repository`

### Task 2: `limits.tasks`, and a run that works on several jobs

**Files:**
- Modify: `internal/config/config.go`, `internal/cli/initgates.go` (the `limits:` line), `internal/engine/run.go`, `internal/engine/engine.go` (`say`, `usedLocal`)
- Test: `internal/config/config_test.go`, `internal/engine/parallel_test.go` (new), `internal/engine/helpers_test.go`, `internal/cli/*_test.go` where a config is written

**Interfaces:**
- Consumes: Task 1's locks.
- Produces: `config.Limits.Tasks int`, the yaml key `limits.tasks`, default 3. An explicit value below 1 is the error `limits.tasks: must be at least 1`. `init` writes `limits: { tasks: 3, workers: 4, … }`.
- The scheduler in `Run`:
  - It keeps the set of jobs that have a step running. `next` takes that set and skips those jobs, without calling them busy.
  - While fewer than `limits.tasks` steps run, it takes the oldest free job, with its handle, and starts `r.work(runCtx, h)` in a goroutine. The goroutine releases the handle and sends `{job.Job, error}` back on a channel.
  - When nothing more can start and a step is running, it waits for a result. If a slot is free, it also looks at the store again after `lookPause` (a package variable, 1 s), so that a job approved meanwhile starts.
  - `busyWait` and `busyPause` work as now, but only count while no step of this run is going.
  - The first error that is not the cancel of `runCtx` halts the run: the scheduler cancels `runCtx`, starts nothing more, waits for all steps, and returns that error through `halted`. If the caller's `ctx` is done, it waits for all steps and returns `ctx.Err()` itself, unwrapped.
  - `breaker` runs in the scheduler as results arrive, so "in a row" means in the order in which jobs finish their steps.
- State that steps of several jobs share:
  - `say` writes one whole line at a time, under a mutex that also guards `usedLocal` and `toldLocal`.
  - `run.unproven` is guarded too, or only touched by the scheduler.
- With `limits.tasks: 1`, a run does what it does today. The shared test configs get `tasks: 1`, so the existing tests keep their order of events. Don't change what an existing test asserts.

- [ ] **Step 1: Write the failing tests.** Make jobs overlap with a `runnerFunc` that waits until the steps it expects have arrived, with a 30 s limit that fails the test. Don't use sleeps. All use `limits.tasks: 3` unless they say otherwise.
  - `TestJobsRunAtOnce`: three approved jobs. The first worker step of each waits until all three have arrived. All three get a PR, each branch at origin has its own job's commit, and the owner's `git status` and `git worktree list` are as before.
  - `TestNoMoreJobsAtOnceThanTheLimit`: four jobs, `tasks: 2`. The most jobs ever seen in a step at once is 2, and all four finish.
  - `TestStuckJobFreesItsSlot`: `tasks: 1`, and the manager of job 1 says it is stuck. Job 2 gets its PR.
  - `TestNewWorkStartsInAFreeSlot`: job 1's worker waits. Another engine approves job 2. Job 2 reaches `ready` or `pr-open` before job 1's worker is let go.
  - `TestHaltStopsEveryJob`: jobs 1 and 2 are both in a worker step, and the gateway rejects the key for job 1. `Run` returns `ErrHalted` with the key as the reason. Neither job is stuck, neither has a `stuck.md`, and a second `Run` with a good key finishes both.
  - `TestCancelStopsEveryJob`: two jobs are in worker steps that run `sleep 60`. A cancel makes `Run` return exactly `context.Canceled` in under 15 s. Both jobs are `working` in phase `work`, and no process of either is left.
  - `TestBreakerCountsAcrossParallelJobs`: Bob fails for two jobs that run at once. The run halts and names both.
  - `TestNoteReachesOnlyItsJob`: while jobs 1 and 2 are both working, `Steer(2, note)`. The next `next` prompt of job 2 has the note, and no prompt of job 1 does.
  - `TestParseTasks` (config): the default is 3, 5 is read, and 0 is refused with the message above.
- [ ] **Step 2: Run them to see them fail.** `go test ./internal/config ./internal/engine -run 'AtOnce|FreesItsSlot|InAFreeSlot|EveryJob|AcrossParallel|OnlyItsJob|ParseTasks' -count=1`
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Verify.** The same command with `-race -timeout 20m`: PASS, with no race reported. Then the checks from Global Constraints.
- [ ] **Step 5: Commit** `feat: a run works on several jobs at once`

### Task 3: Tidy up before the last fixes

No behaviour changes in this task. It is three commits, so that each can be reviewed alone.

**Files:**
- Modify: `internal/engine/working.go`, `internal/engine/reviewstep.go`, `internal/runtime/runner.go`, `internal/runtime/runner_test.go`, `internal/engine/helpers_test.go`, and the tests named below
- Create: `internal/engine/integrity.go`, `internal/engine/replan.go`, `internal/engine/outcome.go`

- [ ] **Step 1: Split `working.go`** (813 lines) by moving functions, with no edits to their bodies:
  - `integrity.go`: `integrityPhase`, `integrityPrompt`, `writeIntegrity`, and from `reviewstep.go` `leftRed` and `notThisTaskReport` with the helpers that only they use.
  - `replan.go`: `replan`, `saveWithPlan`, `finishPlan`, `planChangedWhy`, `ManagerChanged`.
  - `outcome.go`: what ends a step, for any stage: `giveUpAt`, `halt`, `afterFailure`, `withSaveError`, `forgetResults`, `removeFile`, `cut`, `stuckReason`.

  Verify: `go build ./... && go test ./internal/engine -count=1 -timeout 30m` passes. Commit `refactor: split the working stage by what its parts do`.
- [ ] **Step 2: Remove the dead steering of a running step.** Nothing sets `runtime.Request.Steer` any more. Delete the field, `drainSteer`, and the tests `TestRunSteering` and `TestRunSteerAfterEnd`. Verify: `grep -rn "drainSteer\|\.Steer <-\|req.Steer" internal` prints nothing, and `go test ./internal/runtime -count=1` passes. Commit `refactor: remove the steering of a running step`.
- [ ] **Step 3: Make two tests pass alone.** `go test ./internal/engine -run 'TestReworkGoesToItsStage/publishing' -count=1` and `go test ./internal/engine -run 'TestReworkFromPublishingAfterForeignPush$' -count=1` fail today, though both pass in the full package run. Find what each one gets from an earlier test (the job template cache and the fake gateway's record of calls are the suspects), and give it to the test itself. Don't loosen an assertion. Verify: both commands pass, and so does the full package. Commit `test: two tests no longer lean on the ones before them`.

### Task 4: What plan 3 left open

**Files:**
- Modify: `internal/decide/log.go`, `internal/engine/manager.go`, `internal/engine/integrity.go`, `internal/engine/working.go`, `internal/engine/workers.go`, `internal/engine/checkstep.go`
- Test: `internal/decide/decide_test.go`, `internal/engine/working_test.go`, `internal/engine/workers_test.go`, `internal/engine/steer_test.go`

**Interfaces:**
- Consumes: the files as Task 3 left them.
- Produces: `decide.Record` gets `Head string` (json `head,omitempty`), the commit that an integrity decision judged. `func LastAt(path string, pass int, kind, head string) (json.RawMessage, bool, error)` is `Last` for one head. `Engine.decide` takes the head, which is `""` for `next` and the conflict decisions.

The four fixes:
1. **A clean integrity verdict counts only for the commit it judged.** When a job is verified again in the same pass with a new head (the base moved, or someone pushed), the manager is asked again. For the same head it is not.
2. **A kept note is cleared only once a worker has read it.** `workStep` clears `job.Notes` only if `workPhase` had a pending piece to run. Otherwise the notes stay for the manager's next decision.
3. **A clone that cannot be removed does not stop the job.** After the piece's outcome is saved, a failed removal is a warning on `Out` (`e.warn`). `workPhase` removes what is left before it makes a clone there.
4. **A new gate to pass starts the count of progress afresh.** When `holdToBase` turns a gate into one that must pass, it clears `job.Progress` and `job.Unknown` in the same save as the new `PlanHash`. Only a change of the base does this, so a job can't keep itself going with it. Nothing is cleared if the set of gates that must pass is the same.

- [ ] **Step 1: Write the failing tests.**
  - `TestIntegrityIsAskedAgainForANewHead`: a job passes its gates and the integrity check, and then the base moves before the review. Two integrity decisions are in the log, with different heads, and the second prompt has the new head's diff. Scripted to flag a problem the second time, the job does not reach the reviewers.
  - `TestIntegrityIsNotAskedTwiceForOneHead`: a run stopped right after the decision was saved. The next run asks no second time.
  - `TestNoteNoWorkerReadIsKept`: a job in phase `work` with a note and no pending piece. After `workStep`, the note is still in `job.Notes`, and the next `next` prompt has it.
  - `TestCloneThatCannotBeRemovedIsAWarning`: `removeClone` returns an error. The piece is merged, the job goes on to `verify`, and `Out` has `warning: job 1:`.
  - `TestNewMustPassGateStartsTheCountAfresh`: `stall-passes: 2`. A gate set aside as `not this task` turns green on the base and is red on the job's work. The job is not stuck before it has had 2 passes without progress after that, and `job.Progress` has no entry from before.
  - `TestLastAt` (decide): it finds the right head among two records of one pass, and `false` for another head.
- [ ] **Step 2: Run them to see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Verify.** The new tests, then the checks from Global Constraints.
- [ ] **Step 5: Commit** `fix: close the gaps that the manager's cycle still had`

### Task 5: Tokens per worker

**Files:**
- Modify: `internal/job/job.go`, `internal/engine/workers.go`, `internal/cli/show.go`, `internal/tui/agent.go`
- Test: `internal/engine/workers_test.go`, `internal/cli/cli_test.go`, `internal/tui/agent_test.go`

**Interfaces:**
- Produces: `job.Piece.Tokens int64`, what the workers of the piece have used, also those that failed or were stopped. `workDone` adds to it in the same save as the job's cost. A piece that is run again adds to its figure.
- `factory show` prints, after the line with the job's cost, for a job that has pieces:

      workers of pass 2:
      - worker 1 (merged): 12345 tokens, fix the parser
      - worker 2 (failed): 800 tokens, fix the linter

  The text is the first line of the instruction, cleaned as `plainLine` does. The state is the piece's `State`.
- The `tui` job view takes the current pass's workers from `job.Pieces`, not from the `next` decision, with `piece: <instruction> (12345 tokens)`. So a piece that was redone after a conflict shows its own instruction. Earlier passes stay as they are, without figures: the job keeps only the pieces of its current pass.

- [ ] **Step 1: Write the failing tests.**
  - `TestPieceCountsItsTokens`: two workers use 500 and 250 tokens, and one of them fails. Each piece has its own figure, and the job's cost has gone up by 750.
  - `TestShowPrintsTheWorkers`: the three lines above, for two pieces in those states.
  - `TestAgentViewShowsAPieceDoneAgain`: a pass with a piece in state `conflict` and the one that redoes it. Both are listed, each with its own instruction and tokens.
- [ ] **Step 2: Run them to see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Verify.** The new tests, then the checks from Global Constraints.
- [ ] **Step 5: Commit** `feat: show the tokens of each worker`

### Task 6: Docs and skill

**Files:**
- Modify: `docs/factory.md`, `internal/cli/skill.md`, `README.md` (only the paragraph about the `factory` program), `docs/superpowers/specs/2026-12-15-managed-tasks-design.md`
- Test: `internal/cli/skill_test.go` (existing)

- [ ] **Step 1: Write the docs.** Check each claim against the code.
  - **Commands:** `factory run` is "work through all approved jobs, several at once". `run` still picks the oldest first, picks up what is approved or reworked while it runs, and is one per repo.
  - **Config table:** `limits.tasks`, default `3`: how many jobs one `run` works on at once; at least 1; read when the run starts.
  - **A new section, "Jobs at once":**
    - Up to `limits.tasks` jobs, each with up to `limits.workers` workers, so 12 agents with the defaults. Say what that means for the machine and for the gateway's rate limit: a step that is rate-limited waits and tries again.
    - **Gates of different jobs run at the same time, on one machine.** A gate that uses a fixed port, a shared database or a shared cache directory can fail because of another job. Set `limits.tasks: 1` for such a repo, or make the gate pick its own port or directory.
    - Two jobs that change the same files don't see each other. The second one meets the first when its PR is merged: the base has moved, and its manager gets the conflict.
    - What halts a run stops all of its jobs where they are.
  - **Limits and cost:** tokens per worker in `factory show` and the `tui`. "Two jobs in a row" for Bob's failures is in the order they end.
  - **Watching and steering:** several jobs can be live. A note goes to the job that is open.
  - **Where files are:** `owner-repo.lock`, beside the job directories.
  - **How a job is worked:** a gate that must pass because the base turned it green starts the count of progress afresh. The integrity check is asked again if the commit changes within a pass.
  - **`skill.md`:** the `run` line. `status` can show several `working` jobs, and that is normal.
  - **The spec:** "Status" becomes `implemented, plans 1 to 4`. Under "Breaking changes", say that the `legacy` listing was not built, because nobody had jobs of the old version.
- [ ] **Step 2: Verify.** `grep -n "one at a time\|one job at a time" docs/factory.md internal/cli/skill.md README.md` has no claim that jobs run one at a time. `go test ./internal/cli -count=1` passes.
- [ ] **Step 3: Commit** `docs: a run works on several jobs at once`
