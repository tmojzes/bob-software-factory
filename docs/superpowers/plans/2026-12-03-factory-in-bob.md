# The factory from inside Bob Shell — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let a Bob session drive the `factory` CLI: every spawned command loses the Bob session marker, and `factory skill` installs the Bob skill that knows the workflow.

**Architecture:** One behavior change in `internal/proc` (the choke point every spawned command goes through) makes nesting possible. A new `skill` command in `internal/cli` embeds a SKILL.md and installs it into `~/.bob/skills/factory/`. The builder prompts get one guard line. Docs record the new Bob facts.

**Tech Stack:** Go 1.26, stdlib + existing deps only (`go.yaml.in/yaml/v3`, `golang.org/x/sync`).

**Spec:** `docs/superpowers/specs/2026-12-03-factory-in-bob-design.md`

## Global Constraints

- `go test -race` green on every package this plan touches; golangci-lint 0 issues (repo rules, `docs/superpowers/plans/2026-12-02-local-config.md`).
- Commits are one line, no attribution or session lines (repo rule).
- No new dependencies.
- This sandbox: Go 1.26.0 (mise), git 2.53.0, Bob Shell 2.1.0. Pre-existing failures that are **out of scope**: `internal/gitx` TestPushFailsLocally/worktree and the `internal/engine` chmod-injection tests (they inject failures by permission bits, which root ignores), and `internal/proc`'s two job-control tests (`/bin/sh` is dash here). Full-suite green is the owner's macOS run.
- `BOB_API_KEY` sits in `~/work/keys/bob-api-key`. Never print, log, or commit it.
- `usage()` is generated from the commands table (`internal/cli/cli.go:63`); `TestHelp`'s command list and `TestWrongArguments`' cases in `internal/cli/cli_test.go` are hand-maintained and grow with every new command.

## Review Focus

1. `BOB_SESSION` set to an **empty string** still trips Bob's guard (it checks presence, not value) — the strip must remove it too. Test: Task 1's proc test table includes the empty value.
2. `~/.bob/skills/factory` existing as a regular **file** (not a directory) must fail as one clean line, exit 1, nothing written. Test: Task 3.
3. `HOME` unset (`os.UserHomeDir` error) must fail as one clean line, exit 1, not panic. Test: Task 3.
4. A `description` over **1024 characters** is silently truncated in Bob's skill listing, cutting its triggers. Test: Task 3 asserts the frontmatter description is present and under 1024 bytes.
5. The strip must cover **checks and git hooks**, not only bob — every spawn. Test: Task 4's e2e asserts the marker is absent in a check, a pre-push hook, and the fake bob.

---

### Task 1: Strip the session marker in proc.Run

**Files:**
- Modify: `internal/proc/proc.go` (the env rebuild in `Run`, and the `KeyVariable` / `Cmd.Env` comments)
- Test: `internal/proc/proc_test.go` (next to TestRunKeepsTheKey, ~line 480)
- Test: `internal/bob/bob_test.go` (next to TestBobGetsTheKey, ~line 596)

**Interfaces:**
- Consumes: nothing new.
- Produces: behavior only — every command `proc.Run` spawns, and only those, loses `BOB_SESSION` from its inherited environment. `Cmd.Env` semantics unchanged.

- [ ] **Step 1: Write the failing proc test**

Add to `internal/proc/proc_test.go`, next to TestRunKeepsTheKey:

```go
// A Bob session marks everything it runs, and bob refuses to start under
// the marker, so no spawned command may see it — not even an empty value.
func TestRunStripsTheSessionMarker(t *testing.T) {
	for _, value := range []string{"1", ""} {
		t.Run("BOB_SESSION="+value, func(t *testing.T) {
			t.Setenv("BOB_SESSION", value)
			res, err := Run(t.Context(), Cmd{Args: shell(`printf %s "${BOB_SESSION-unset}"`), Timeout: limit})
			if err != nil {
				t.Fatal(err)
			}
			if res.Stdout != "unset" {
				t.Errorf("the command sees %q", res.Stdout)
			}
		})
	}
}
```

- [ ] **Step 2: Write the failing bob-layer test**

Add to `internal/bob/bob_test.go`, next to TestBobGetsTheKey, reusing its `setup`/`everything`/`request` helpers:

```go
func TestBobGetsNoSessionMarker(t *testing.T) {
	t.Setenv("BOB_API_KEY", "sk-test-0123456789")
	t.Setenv("BOB_SESSION", "1")
	setup(t, everything(fakebin.Response{Sh: `test -n "$BOB_API_KEY" && test -z "${BOB_SESSION+x}"`}))
	if _, err := (Runner{}).Run(context.Background(), request(t)); err != nil {
		t.Errorf("%v", err)
	}
}
```

- [ ] **Step 3: Run both to verify they fail**

Run: `go test ./internal/proc/ -run TestRunStripsTheSessionMarker -count=1 -v` and `go test ./internal/bob/ -run TestBobGetsNoSessionMarker -count=1 -v`
Expected: both FAIL — the command sees `1`, and the fake bob's `test -z` fails.

- [ ] **Step 4: Implement the strip**

In `internal/proc/proc.go`: add a constant next to `KeyVariable` — `sessionVariable = "BOB_SESSION"` — with a comment saying Bob refuses to start under it, so it is stripped like the key (the factory must work when a Bob session runs it). In `Run`, extend the existing `slices.DeleteFunc` on `cmd.Environ()` to drop both `KeyVariable+"="` and `sessionVariable+"="` prefixes. Update the `Cmd.Env` comment to say the inherited environment is without the key and the session marker.

- [ ] **Step 5: Run both to verify they pass**

Run: `go test ./internal/proc/ -run 'TestRunStripsTheSessionMarker|TestRunKeepsTheKey' -count=1 -v` and `go test ./internal/bob/ -run 'TestBobGetsNoSessionMarker|TestBobGetsTheKey' -count=1 -v`
Expected: all PASS.

- [ ] **Step 6: Commit**

```bash
git add internal/proc/proc.go internal/proc/proc_test.go internal/bob/bob_test.go
git commit -m "feat: let the factory run inside a bob session"
```

### Task 2: The builder stays off factory commands

**Files:**
- Modify: `internal/prompt/build.tmpl` (the `builder-rules` Rules list)
- Modify: `internal/prompt/rebuild.tmpl` (its Rules list)
- Test: `internal/prompt/prompt_test.go`

**Interfaces:**
- Consumes: nothing.
- Produces: nothing other tasks use. (Reviewers and spec-writers are already prompt-barred from running commands at all; only the builder has tools, so only the builder prompts change.)

- [ ] **Step 1: Write the failing test**

Add to `internal/prompt/prompt_test.go`, in the style of TestBuilderRules:

```go
func TestBuilderStaysOffFactoryCommands(t *testing.T) {
	for _, p := range []string{Build("spec", nil), Rebuild("spec", "", nil, false, nil)} {
		if !strings.Contains(p, "Do not run any factory command") {
			t.Errorf("the rule is missing:\n%.200s", p)
		}
	}
}
```

- [ ] **Step 2: Run it to verify it fails**

Run: `go test ./internal/prompt/ -run TestBuilderStaysOffFactoryCommands -count=1 -v`
Expected: FAIL — the rule is missing from both prompts.

- [ ] **Step 3: Add the rule line to both builder templates**

Add this exact line to the Rules list in `internal/prompt/build.tmpl` and to the Rules list in `internal/prompt/rebuild.tmpl`, next to the other "Do not …" rules:

```
- Do not run any factory command. You are one job of the factory, and what happens next is decided outside you.
```

- [ ] **Step 4: Run the prompt tests**

Run: `go test ./internal/prompt/ -count=1`
Expected: PASS (all of them; the templates still parse — TestFilledTemplateParses).

- [ ] **Step 5: Commit**

```bash
git add internal/prompt/build.tmpl internal/prompt/rebuild.tmpl internal/prompt/prompt_test.go
git commit -m "feat: tell the builder to stay off factory commands"
```

### Task 3: `factory skill`

**Files:**
- Create: `internal/cli/skill.md` (the embedded SKILL.md)
- Create: `internal/cli/skill.go`
- Modify: `internal/cli/cli.go` (the commands table, `internal/cli/cli.go:63`)
- Test: `internal/cli/skill_test.go` (new)
- Test: `internal/cli/cli_test.go` (TestHelp's list, TestWrongArguments' cases)

**Interfaces:**
- Consumes: `writeNew(path, text string, mode fs.FileMode) error` and `alreadyThere(path string) error` from `internal/cli/initcmd.go` (same package).
- Produces: `func (a *app) skill(ctx context.Context, _ []string) error` registered in the commands table; package var `skillText string` holding the embedded SKILL.md, which `skill_test.go` compares against the installed file.

- [ ] **Step 1: Write skill.md**

Create `internal/cli/skill.md`. The frontmatter is exactly this (Bob loads the skill by directory name `factory`; the `description` is the trigger, phrased as user requests, and must stay under 1024 bytes):

```markdown
---
name: factory
description: >
  Use when the user wants to drive the factory: queue a feature for the
  repository, have its spec written, see what the factory is doing, approve
  or reject a spec, start or watch a build, rework or drop a job, or open
  its pull requests.
---
```

The body's wording is yours; it must cover, in this order: (1) one paragraph on what the factory is — the `factory` CLI, the user is the only one who approves a spec, reviews a PR, or drops a job, and a job either goes on by itself or gets stuck with a written reason; (2) the commands, one line each, run with the command tool in the repo the user is in — `add`, `spec`, `show`, `approve`, `reject`, `run`, `status`, `rework`, `drop` (wording from docs/factory.md's daily loop); (3) a Rules section transcribing the spec's "The skill" rules: show the spec and wait for the user's explicit yes before `approve`, and the same for rework notes and `drop`; start `run`, `spec` and `init` detached — the command tool's background mode, or `nohup` with stdout and stderr to a file — never as one blocking call, while `add`, `show`, `approve`, `rework`, `status` and `drop` are quick foreground calls; "another factory run is active" is fine, say so; when the tool reports a background command finished, run `status` once and say what changed — spec-ready (show the spec), stuck (what `show` prints), pr-open (the link), done — and whenever the user asks; when `run` has ended but `status` still shows `approved` or `rework`, start another run; `building` for a long stretch is normal, a step can run to its 45-minute limit; retry `approve` and `rework` that answer "try again later"; if the key is missing, say Bob must be started with `BOB_API_KEY` exported; do not edit a spec, `.factory.yml`, or anything under `.factory/` unless the user asks for exactly that.

- [ ] **Step 2: Write the failing tests**

Create `internal/cli/skill_test.go` in the shape of TestInitLocal (`internal/cli/init_test.go:236`). The fixture's hermetic environment gives every test a temp `HOME`; resolve it with `os.UserHomeDir()`. Cover:

- `f.want(0, "skill")` prints `wrote <path>` plus a guidance line that mentions the next task and `BOB_API_KEY`; the file at `$HOME/.bob/skills/factory/SKILL.md` exists with content equal to `skillText`; the `factory` directory has mode `0700|os.ModeDir` and the file `0600`.
- It works outside a repo: `t.Chdir(t.TempDir())` then `f.want(0, "skill")` still exits 0 (use a fresh fixture so HOME is fresh).
- Never overwrite: a second `f.want(1, "skill")` says the path exists on one line and leaves the file unchanged; the same for a symlink at the SKILL.md path and a directory there (target of the symlink stays untouched, as TestInitLocal checks).
- `$HOME/.bob/skills/factory` as a regular **file**: `f.want(1, "skill")`, one clean line on stderr, nothing written.
- `HOME` unset: `t.Setenv("HOME", "")`, `f.want(1, "skill")`, one clean line.
- Description fits the listing: the frontmatter (between the first and second `---`) contains `name: factory`, and the bytes after `description:` in it are non-empty and at most 1024.
- Cancelled: `runMain` with an already-cancelled context returns code 1, says `stopped: no SKILL.md was written` on one line, and writes nothing.

Extend `internal/cli/cli_test.go`: add `"skill"` to TestHelp's command list and `{"skill", "x"}` to TestWrongArguments' cases.

- [ ] **Step 3: Run to verify they fail**

Run: `go test ./internal/cli/ -run 'TestSkill|TestHelp$|TestWrongArguments' -count=1 -v`
Expected: FAIL — no command `skill`.

- [ ] **Step 4: Implement skill.go and register the command**

Create `internal/cli/skill.go`:

```go
//go:embed skill.md
var skillText string
```

with `func (a *app) skill(ctx context.Context, _ []string) error` that: returns `ctx.Err()` first (so a cancelled command writes nothing and prints the stopped message); resolves `os.UserHomeDir()` (its error is the command's failure); `os.MkdirAll(filepath.Join(home, ".bob", "skills", "factory"), 0o700)`; writes `SKILL.md` there through `writeNew(path, skillText, 0o600)`; then prints `wrote <path>` and this guidance, as init does:

```
Bob loads the skill in its next task. spec and run need BOB_API_KEY in Bob's environment: start Bob with the key exported.
```

Register in the commands table in `internal/cli/cli.go`, right after the `init` entry (both are setup commands; usage order follows the table):

```go
{name: "skill", help: "install the Bob skill that drives the factory", run: (*app).skill, stopped: "stopped: no SKILL.md was written"},
```

- [ ] **Step 5: Run to verify they pass**

Run: `go test ./internal/cli/ -run 'TestSkill|TestHelp$|TestWrongArguments|TestHelpAligned' -count=1 -v`
Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add internal/cli/skill.md internal/cli/skill.go internal/cli/skill_test.go internal/cli/cli.go internal/cli/cli_test.go
git commit -m "feat: factory skill installs the bob skill"
```

### Task 4: End-to-end pin

**Files:**
- Test: `internal/cli/e2e_test.go` (the `TestEndToEnd`/"to a PR" subtest, ~line 135)

**Interfaces:**
- Consumes: Task 1's strip (this test fails without it).
- Produces: nothing.

- [ ] **Step 1: Extend the "to a PR" e2e**

In the subtest: add `t.Setenv("BOB_SESSION", "1")` next to `p := newProgram(t)`; make the first upstream check `test -z "${BOB_API_KEY+x}" && test -z "${BOB_SESSION+x}"`; add `test -z "${BOB_SESSION+x}"` to the pre-push hook script; make the fake bob's script `test -n "$BOB_API_KEY" && test -z "${BOB_SESSION+x}" && ` + the existing `work`.

- [ ] **Step 2: Run it**

Run: `go test ./internal/cli/ -run 'TestEndToEnd/to_a_PR' -count=1 -v`
Expected: PASS. (This pins Task 1 end to end; before Task 1 the fake bob's `test -z` fails. `p.keyNowhere()` already proves the key side.)

- [ ] **Step 3: Commit**

```bash
git add internal/cli/e2e_test.go
git commit -m "test: the session marker reaches neither bob nor the checks"
```

### Task 5: Docs

**Files:**
- Modify: `docs/factory.md` (daily loop ~line 49; the "not inside Bob" sentence ~line 41)
- Modify: `README.md` (the `factory` Program paragraph, ~line 124)
- Modify: `docs/bob-probe.md`

**Interfaces:**
- Consumes: the finished feature.
- Produces: nothing.

- [ ] **Step 1: docs/factory.md**

Replace the sentence "Run `factory` from a normal shell, not inside Bob: Bob refuses to start inside another Bob session." with one sentence pointing to a new `## Inside Bob` section. Add `factory skill` to the daily-loop list. Write the section covering: what the skill does (drives the daily loop, shows specs, waits for your explicit approval); `factory skill` installs it to `~/.bob/skills/factory/SKILL.md`, never overwriting — update by removing the directory and installing again; Bob loads it in its next task; `spec` and `run` need `BOB_API_KEY` in Bob's environment — a `/login`-stored key never reaches the commands a session runs, so start Bob with the key exported; a repo with the prompt factory's `.bob/skills/factory/` shadows the global skill there; long commands (`run`, `spec`, `init`) run in the command tool's background mode, and the session watches on events and on demand, not on a poll loop.

- [ ] **Step 2: README.md**

Add one clause to "The `factory` Program" paragraph: the factory can be driven from inside a Bob session, and `factory skill` installs the skill for it (link to docs/factory.md's Inside Bob section).

- [ ] **Step 3: docs/bob-probe.md**

Add a section `## What Bob 2.1.0 does about nesting and skills`, recording the five facts this feature relies on, each marked observed or from code, in the doc's existing style: (1) observed — `bob run` refuses to start when `BOB_SESSION` is in the environment, whatever its value, and starts without it (`BOB_SESSION=x env -u BOB_SESSION bob run …` passes the guard and fails on the missing key instead); (2) from code — `--allow-nested` is dead in 2.1.0, registered only behind a hardcoded-off dev gate, reachable by no flag, setting or env var; (3) from code — Bob itself deletes `BOB_SESSION` when it re-spawns itself nested (and sets `BOB_SUPERVISED`, which only gates the interactive supervision a headless run never reaches), and a headless `bob run` sets `BOB_SESSION` again for the commands it runs, so the strip must happen at every spawn; (4) from code — skills load from `~/.bob/skills/<name>/SKILL.md` in every workspace regardless of trust, interactive and headless; the directory name is the skill name (kebab-case, at most 64 characters) and the frontmatter name is ignored; a workspace skill shadows a global one of the same name; the `description` is the trigger and is truncated at 1024 characters in the listing; an installed skill appears in the next task; (5) from code — a key stored by `/login` stays in Bob's settings store and never reaches the environment of commands a session runs, while a key exported when Bob starts does.

- [ ] **Step 4: Verify the docs build nothing, break nothing**

Run: `go test ./internal/cli/ ./internal/prompt/ -count=1`
Expected: PASS (usage list, help text and prompt tests unaffected by the docs).

- [ ] **Step 5: Commit**

```bash
git add docs/factory.md README.md docs/bob-probe.md
git commit -m "docs: the factory inside bob"
```
