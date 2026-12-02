# Local Config Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A repo can be driven by a config that lives with the owner, outside the repo, for other teams' repos that will not accept `.factory.yml`.

**Architecture:** The engine gets a directory for a local config. When `factory.yml` exists there, every config read (now, at `CheckedBase`, at publish) uses it instead of `origin/<base>`, and custom reviewers come from its `reviewers/`. A job records a hash of the local config it was checked with; review and publish send the job back to its checks when the hash differs. The CLI wires the directory, adds `init --local` and names the config in `show`.

**Tech Stack:** Go 1.26, stdlib, go.yaml.in/yaml/v3.

**Spec:** docs/superpowers/specs/2026-12-02-local-config-design.md

## Global Constraints

- Module `github.com/tmojzes/bob-software-factory`, `go 1.26.0`; only stdlib, `go.yaml.in/yaml/v3`, `golang.org/x/sync`.
- Local config directory: `${XDG_CONFIG_HOME:-~/.config}/factory/<repo-id>/`, file `factory.yml`, reviewers in `reviewers/<name>.md`. `<repo-id>` is the ID the state directory uses (`gitx.Owner.RepoID`). A relative `XDG_CONFIG_HOME` is ignored, as `XDG_STATE_HOME` is.
- The local file wins whenever it exists. In local mode nothing is read from the repo's `.factory.yml` or `.factory/reviewers/`.
- Nothing a job changes can change its own checks, reviewers or protected paths. Nothing is published that was not checked and reviewed under the config in force.
- Repos with `.factory.yml` on `origin/<base>` and no local file behave exactly as today.
- No test calls real Bob, real `gh` or the network; all tests pass with `go test -race ./...`; `golangci-lint run ./...` reports 0 issues.
- Nothing repo-, company- or person-specific in code, tests or docs (public repo). No attribution or session lines in commit messages.

## Review Focus

1. A local `factory.yml` that does not parse: every command that reads config fails with one line naming the local path; no job changes stage.
2. The owner edits the local config or a local reviewer file after a job's checks: the job is checked again before anything is reviewed or published.
3. The owner adds or removes the local file while a job is in `reviewing` or `publishing`: same as 2 (switching counts as a change).
4. A reviewer listed in the local config with no file in the local `reviewers/` and no built-in: an error naming the local directory, not a commit.
5. A local `factory.yml` whose `base` names a branch origin does not have: the error names that branch and the local file.

---

### Task 1: Local config in the engine

**Files:**
- Modify: `internal/engine/engine.go` (Engine field, loadConfig, fetchedConfig, configAt, baseConfig), `internal/engine/checkstep.go` (set ConfigHash with CheckedHead), `internal/engine/reviewstep.go` (reviewers, whatReviewed), `internal/engine/publishstep.go` (prove / publishStep), `internal/job/job.go` (field), `internal/review/review.go` (Load source), `internal/config/config.go` (names)
- Test: `internal/engine/localconfig_test.go`, `internal/review/review_test.go`, `internal/config/config_test.go`

**Interfaces:**
- Produces:
  - `config.LocalFile = "factory.yml"`, `config.LocalReviewers = "reviewers"`.
  - `engine.Engine.LocalConfig string`: the local config directory, "" for none. Local mode is on when `<LocalConfig>/factory.yml` exists (read at most 1 MB; a directory or unreadable file is an error, not "absent").
  - `job.Job.ConfigHash string`: "" when the job was checked under a repo config; otherwise `"local:" + hex sha256` over `factory.yml` and, in the order the config lists reviewers, each reviewer's name and the content of its local file if there is one.
  - `type review.Files func(ctx context.Context, name string) (content []byte, where string, err error)`; `err` wraps `gitx.ErrNoFile` when there is no such file. `review.AtCommit(o gitx.Owner, commit string) Files` (today's behaviour) and `review.InDir(dir string) Files` (reads `<dir>/<name>.md`, at most 1 MB).
  - `review.Load(ctx context.Context, files Files, names []string) ([]Reviewer, error)`; errors name `where` (a commit or a directory).
  - `(*Engine) configHash(ctx context.Context, cfg config.Config) (string, error)`: "" in repo mode.

- [ ] **Step 1: Write failing tests** in `internal/engine/localconfig_test.go` (use the existing fixture; give it a local config directory under `t.TempDir()`):
  - `TestLocalConfigWins`: origin has no `.factory.yml`; a local `factory.yml` with one check and one reviewer: a job goes from approved to `pr-open`; the check and reviewer named there are the ones run; `j.ConfigHash` starts with `local:`.
  - `TestLocalConfigWinsOverRepo`: origin's `.factory.yml` lists a check that fails; the local file lists one that passes: the job reaches `pr-open`, and the failing check is never run.
  - `TestLocalReviewers`: `reviewers/spec.md` in the local directory is the instructions the spec reviewer's prompt gets; a `.factory/reviewers/spec.md` on origin is ignored.
  - `TestLocalConfigEditedAfterChecks`: edit the local `factory.yml` (or a local reviewer file) while the job is `reviewing`, then step: stage `checking`, no reviewer called, rounds unchanged; same edit while `publishing`: stage `checking`, nothing pushed, no `gh` call.
  - `TestSwitchingConfigCountsAsChange`: a job checked under the repo config gets a local file before publishing: back to `checking`; and the reverse.
  - `TestBadLocalConfig`: a local `factory.yml` that does not parse: `Run` returns an error naming the local path; every job keeps its stage. Also for `Approve`.
  - `TestLocalBaseMissing`: local `base: nope`: the error names `nope` and the local file.
  - `TestRepoConfigUnchanged`: without a local file, the existing behaviour holds (`j.ConfigHash == ""`; the existing engine suite is the main proof).
  - In `internal/review/review_test.go`: `TestLoadFromDir` (a file in the dir replaces the built-in; an empty file is an error; an unknown name with no file is an error naming the directory).
- [ ] **Step 2: Run** `go test ./internal/engine -run 'LocalConfig|LocalReviewers|SwitchingConfig|BadLocalConfig|LocalBase|RepoConfigUnchanged' ./internal/review`. Expected: FAIL (fields and functions undefined).
- [ ] **Step 3: Implement.**
  - `loadConfig`: in local mode parse the local file, take `base` from it (default `main`, as `config.Parse` does), fetch it, return; nothing is read from the owner's working copy or origin's `.factory.yml`. Errors name the local path.
  - `fetchedConfig` and `configAt`: in local mode return the current local config; `baseConfig`'s base check applies to it as well.
  - Check step: set `ConfigHash` from `configHash` in the same save that sets `CheckedHead` and `CheckedBase`, and clear it wherever those are cleared (`forgetResults`).
  - Review step, at its start, and publish step, before `prove`: when `configHash` differs from `j.ConfigHash`, go back to checking with the reason "the config has changed since the checks", using no round and no base return (as the existing "verify is gone" path does). Bounded: the next check step records the new hash.
  - `reviewers()`: `review.InDir(<LocalConfig>/reviewers)` in local mode, `review.AtCommit(e.Owner, j.CheckedBase)` otherwise.
  - `reviewOf` gains `Config string` (= `j.ConfigHash`), so a saved review counts only under the same config.
- [ ] **Step 4: Run** `go vet ./... && go test -race -count=1 -timeout 30m ./internal/config ./internal/review ./internal/engine`. Expected: PASS.
- [ ] **Step 5: Commit** `feat: read the config from a local directory when it exists`.

### Task 2: Command line and docs

**Files:**
- Modify: `internal/cli/cli.go` (set `Engine.LocalConfig`), `internal/cli/initcmd.go` (`--local`), `internal/cli/show.go` (config line), `docs/factory.md`, `README.md` (one sentence in the factory section)
- Test: `internal/cli/cli_test.go`, `internal/cli/init_test.go`, `internal/cli/e2e_test.go`

**Interfaces:**
- Consumes: `engine.Engine.LocalConfig`, `config.LocalFile`, `config.LocalReviewers`, `job.Job.ConfigHash`.
- Produces: `factory init --local`; `func localConfigDir(repoID string) (string, error)` in `internal/cli` (`$XDG_CONFIG_HOME` if absolute, else `$HOME/.config`, then `factory/<repo-id>`).

- [ ] **Step 1: Write failing tests:**
  - `TestLocalConfigDir`: absolute `XDG_CONFIG_HOME` is used; a relative one is ignored; the path ends in `factory/<repo-id>`.
  - `TestInitLocal`: `factory init --local` in a repo without `.factory.yml` writes `<dir>/factory.yml` (directory made with mode 0700, file 0600), writes nothing in the repo, says the path and that nothing needs committing; a second run is an error and leaves the file unchanged; `init --local` with a link or directory at the target is an error.
  - `TestShowNamesTheConfig`: `factory show 1` ends with a line `config: <local path>` in local mode and `config: .factory.yml on origin/<base>` otherwise.
  - `TestUsesLocalConfigOnce`: `factory run` in local mode prints `using config <path>` exactly once.
  - `TestEndToEndLocalConfig`: the built binary, origin without `.factory.yml`, a local config: `add`, `spec`, `approve`, `run` reach a PR; nothing under the repo's `.factory*` is created or committed.
  - `TestWrongArguments` gains `init --bogus` (exit 2) and `init --local extra` (exit 2).
- [ ] **Step 2: Run** `go test ./internal/cli -run 'LocalConfig|InitLocal|ShowNames|UsesLocalConfig|EndToEndLocal|WrongArguments'`. Expected: FAIL.
- [ ] **Step 3: Implement.** The engine says `using config <path>` once per command in local mode (engine side, through `Engine.Out`); `docs/factory.md` gets a section "Repos you cannot add files to": where the file goes, that it wins over the repo's, that edits send jobs back to their checks, `init --local`, and how to switch back (delete the local file).
- [ ] **Step 4: Run** `gofmt -l .`, `go vet ./...`, `golangci-lint run ./...` (0 issues), `go test -race -count=1 -timeout 45m ./...`. Expected: no output from gofmt, 0 issues, PASS.
- [ ] **Step 5: Commit** `feat: init --local and show the config in use`.
