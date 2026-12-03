# The factory from inside Bob Shell

## Why

The owner works in Bob Shell and wants to drive the factory from there: queue
features, read and approve specs, start builds, and hear when a job is stuck or
a PR is open, without keeping a second terminal. Today docs/factory.md forbids
this: "Run `factory` from a normal shell, not inside Bob: Bob refuses to start
inside another Bob session."

## Goals

- Every `factory` command works when a Bob session runs it, interactive or
  headless.
- `factory skill` installs a Bob skill that teaches a session to drive the
  factory through the daily loop, with the human as the only one who approves
  a spec, sends a rework note, or drops a job.
- Long builds never sit inside one tool call: `run` is started detached and
  watched through `status`.
- Nothing else changes: durable state, checks, protected paths, PRs.

Non-goals: porting the factory loop into in-session subagents (the prompt
factory in prompt.md already is that); changing Bob; installing the skill
automatically; provisioning or storing `BOB_API_KEY`.

## Approaches

1. **Strip the nesting marker and add a `factory skill` command (chosen).**
   Bob refuses to nest on one environment variable; the factory can stop
   passing it, and a skill files the workflow into every session.
2. Nesting fix only, no skill. Rejected: each session improvises how to drive
   the CLI, nothing holds the rules that matter (show the spec before
   approve, run detached), and a blocking `run` call dies with the tool
   timeout.
3. Rebuild the loop as in-session subagents. Rejected: it duplicates in
   prompts what the CLI does in code — git, checks, PRs, durable state.

## Design

### The nesting fix

- `proc.Run` (internal/proc/proc.go) strips `BOB_SESSION` from the inherited
  environment of every command it spawns, next to the `BOB_API_KEY` strip
  that is already there. One choke point, every spawn: bob, the checks, git,
  gh.
- Why this is sound, from Bob 2.1.0's own code: the guard is exactly
  `process.env.BOB_SESSION && !allowNested`; `allowNested` is dead in 2.1.0
  (registered behind a hardcoded dev gate that is off, reachable by no flag
  or setting); Bob itself deletes `BOB_SESSION` when it re-spawns itself
  nested. A headless `bob run` sets `BOB_SESSION` again for the commands it
  runs, so the strip must happen at every spawn — which this one change does.
- `BOB_SUPERVISED` is passed through untouched: it only suppresses
  interactive supervision, which a headless run never reaches.
- docs/factory.md's "not inside Bob" line becomes an "Inside Bob" section.

### `factory skill`

- A new command, no flags, no repo needed, modelled on `init --local`, the
  precedent for writing outside the repo: directories made 0700, file written
  0600 through `O_EXCL` (writeNew), never over anything that exists —
  "exists already, and is not overwritten", exit 1. Prints `wrote <path>` and
  one line of guidance. `stopped: no SKILL.md was written`. To update, remove
  the directory and install again.
- The skill text is embedded in the binary with `//go:embed`, the way
  internal/spec embeds its template.
- Target: `~/.bob/skills/factory/SKILL.md`, global only. Bob 2.1.0 loads
  skills from there in every workspace, trusted or not, interactive and
  headless. The directory name is the skill name and must be kebab-case
  (it is); the frontmatter `description` is the trigger and is truncated at
  1024 characters in the listing, so it leads with its triggers; the body is
  read in full when the skill is used. The description is written as what a
  user asks for — queue a feature, what does the factory say, approve the
  spec — not the vocabulary of a build task, so the builder and reviewer Bobs
  the factory itself spawns do not mistake the skill for their own
  instructions.
- The name `factory` gives the slash command `/factory`. A repo that has the
  prompt factory's `.bob/skills/factory/` shadows it there, because workspace
  beats global in Bob; that is the documented override, not a collision to
  fix.
- On success the command says the two things a user needs next: Bob picks the
  skill up in its next task, and `spec` and `run` need `BOB_API_KEY` in Bob's
  environment — a `/login`-stored key never reaches the commands a session
  runs.

### The skill

The skill is instructions, not powers: Bob runs it through its ordinary tools
and permissions. Its rules:

- Run `factory` commands in the repo the user is in; map what the user asks
  to add, spec, show, approve, reject, rework, run, status, drop.
- Before `factory approve`, always show the spec — its path, what gets built,
  the open questions — and run approve only when the user said so in this
  conversation. The same for rework notes and drop.
- Start `run`, `spec` and `init` — any command that can run for minutes —
  detached, never as one blocking call: a session's foreground command is
  killed after its timeout, and that kills the command's process group
  mid-step. Use Bob's background command mode, which detaches and captures
  output to files, or `nohup` with stdout and stderr redirected to a file.
  `add`, `show`, `approve`, `rework`, `status` and `drop` are quick and run
  in the foreground. A second run while one is active exits at once with
  "another factory run is active"; that is fine, say so.
- Watch on events and on demand, never on a loop: when Bob reports that a
  background command finished, run `factory status` once and say what
  changed — spec-ready (show the spec), stuck (read what `show` prints),
  pr-open (the link), done. When `run` has ended but `status` still shows
  `approved` or `rework`, start another run the same way. Whenever the user
  asks, run `status` and report; `building` for a long stretch is normal, a
  step can run to its 45-minute limit. No standing poll: every check the
  session makes on its own is a turn on the user's budget.
- Retry `approve` and `rework` that answer "try again later": the run holds
  that job for at most one step.
- If `spec` or `run` says the key is missing, say that Bob must be started
  with `BOB_API_KEY` exported.
- Do not edit a spec, `.factory.yml`, or anything under `.factory/` unless
  the user asks for exactly that.

The factory's own prompts get one line each, in internal/prompt/: the
builder and the reviewers are told to build or review their one job and
never to run factory commands. The skill is global, so without this the
Bobs the factory spawns would see it too, and after the nesting fix
nothing technical would stop a builder from driving the factory itself.

### Docs and tests

- docs/factory.md: `factory skill` in the daily loop; an "Inside Bob" section
  with the skill, the key prerequisite, and the shadowing note. One clause in
  README's factory paragraph.
- docs/bob-probe.md gains what this design learned about Bob 2.1.0 — the
  nesting guard, the dead `--allow-nested`, `BOB_SUPERVISED`, the skills
  directories and their shadowing, the `/login` key — each with its evidence,
  the way the probes are recorded. facts.go is unchanged: no code branches on
  the new facts.
- Tests, at the layers the repo already has: proc — `BOB_SESSION` stripped
  from every spawn, next to TestRunKeepsTheKey; bob — the fake bob receives
  the key and no `BOB_SESSION`, next to TestBobGetsTheKey; cli —
  skill_test.go in the shape of TestInitLocal: temp HOME from hermetic(),
  mode and never-overwrite cases, cancelled; e2e — the real binary run with
  `BOB_SESSION` in its environment through a job to a PR, the fake bob
  asserting the marker never arrived; prompt — the builder and reviewer
  prompts carry the new rule.

## Left to the builder

The skill's exact wording (the rules above are the contract), the guidance
sentence, and whether the e2e smoke also drives one real headless
`bob run` with the skill installed — it costs Bobcoins, and the key sits in
~/work/keys and is never printed.
