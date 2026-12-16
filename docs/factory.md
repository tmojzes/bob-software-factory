# The factory command line

`factory` takes feature requests for a repo in any language. Its agents
are models on the Bob gateway: the factory calls the gateway's OpenAI-compatible
chat completions API itself, over `openai-go`, and does not run `bob`. The planner
writes a plan for each request, and you approve it. Then the builder
builds it, the repo's own gates run, other agents review the result, and the
job waits at `ready` for you to open the pull request. You review the PR and
merge it; in between, a job either goes on by itself or gets stuck with a
written reason.

[What the Bob gateway API does](./api-probe.md) has the probes behind the
gateway and its profiles.

Read [Limits and risks](#limits-and-risks) before the first run.

## Install

It is made for macOS. You need these on your `PATH`:

- Go 1.26 or later, and `git`. Git must be able to fetch from and push to
  `origin` without asking you anything. If your commits are signed, signing must
  work without asking you anything, too: otherwise the merges that the factory
  makes and the builder's commits wait for you, and fail after a time limit.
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

## Upgrading from the bob-CLI factory

The jobs in the state directory survive the move from `bob run`, but their
cost figures do not: the old factory counted Bobcoins and this one counts
tokens, so a job's recorded spend is reset to zero when its
`job.json` is read. The job itself, its stage, plan and files are kept, and the
next save rewrites `job.json` in the new shape. An existing `.factory.yml` with
`step-cost` or `job-cost` is refused; see [.factory.yml](#factoryyml).

The built-in reviewers' instructions have changed, and a review counts only for
the instructions it was given. So a job at `ready`, or one that a built-in
reviewer passed before the upgrade, is reviewed again. One at `ready` goes back
to its gates first, when it is published. That costs tokens.

## The daily loop

Start `factory` in the repo to work on. Any directory or linked worktree of it
will do.

    factory init                 write a starter .factory.yml, once per repo
    factory init --local         or one of your own, outside the repo
    factory init --model ID      the same, with the manager and worker on model ID
    factory init --profile P     the same, for the gateway profile P (bob or litellm)
    factory add "<feature>"      queue a feature
    factory plan                 have the planner write the plan of every queued job
    factory show <id>            read the job's files, plan first
    factory approve <id>...      approve plans
    factory reject <id> "<why>"  have the plan written again, with your reason
    factory run                  work through all approved jobs, oldest first
    factory tui                  watch the jobs live, and steer a running step
    factory publish <id>...      open the PRs of ready jobs
    factory status               list the jobs, and see which ones need you
    factory rework <id> ["note"] send a ready, open-PR or stuck job for another pass
    factory drop <id>            give up on a job
    factory skill                install the skill that drives all this in Bob

A usual day:

1. `factory add "retry failed downloads"`, for each feature. Put `--` first if the
   text starts with a dash.
2. `factory plan`, then `factory show 1`. The plan is a file, and `show` prints
   its path. Edit it as you like: `approve` takes it as it is on disk. A plan with
   open questions that have no answer cannot be approved, so write the answers
   into it.
3. `factory approve 1`, then `factory run`, and do something else.
4. `factory status`. A job whose gates and every reviewer passed waits at
   `ready`. Look at what it changed — the ready gate of `factory tui` shows the
   diff, the gates and the reviews — then `factory publish 1` opens the PR. With
   `auto-publish: true` the run opens it instead. Review the PRs, and merge them
   yourself.
5. If a PR needs work, comment on it and use `factory rework 1`, then
   `factory run`. The builder gets the review threads that are not resolved, the
   reviews, the conversation, the names of failed CI checks, and your note if you
   give one.

`run` ends when there is nothing left that it can work on. A job at `ready` is
like one with an open PR: a stage for you, not work for `run`. While `run` runs,
the other commands can be used on other jobs, and `run` picks up what you
approve or rework. Only one `run` at a time works on a repo.

`approve`, `rework`, `plan` and `run` fetch the base branch from `origin`.
`publish` pushes the job's branch and asks `gh` to open or update the PR.
`status` and `rework` ask `gh` about jobs that have a PR; if that fails, `status`
warns you and still prints the table. `init` asks the gateway; it runs nothing.
`tui` runs the jobs in its own process. The other commands need no network.
Commits are made with your git name, e-mail address and signing settings.

`reject` is for a plan that nothing was built from yet. `drop` removes the job's
checkouts and keeps its other files. It does not touch a branch or PR at `origin`.

## Stages

| Stage | What it means | Needs you |
|---|---|---|
| `queued` | waits for its plan | |
| `planning` | the plan is being written | |
| `plan-ready` | the plan is written | approve plan |
| `approved`, `rework` | waits for `run` | |
| `building` | the builder works on it | |
| `checking` | the gates run | |
| `reviewing` | the reviewers read it | |
| `ready` | the gates and every reviewer passed; the PR waits for you | open the PR |
| `publishing` | it is pushed and the PR is opened | |
| `pr-open` | the PR is open | review PR |
| `stuck` | it cannot go on by itself | read stuck.md |
| `done`, `closed` | the PR was merged, or closed | |
| `dropped` | you gave up on it | |

If you change the plan after you approved it, what the gates and the reviewers
saw stops counting. `run` sends the job back to `plan-ready` before its next step.
`factory publish` does the same if the plan changed while the job was `ready`:
nothing is pushed. A job whose PR is open stays `pr-open` and says `approve plan
(PR outdated)`. Approve the changed plan, and the builder continues on the same
branch. A job that is still `approved`, which no run has started, you can
approve again straight away once its plan has changed.

`status` also finds out what became of the PRs: it sets a job to `done` or
`closed` when its PR was merged or closed, and removes its checkouts. On an open
PR that is not for the current plan, it leaves one comment that says the PR is
outdated and should not be merged.

A round is one pass of the builder, then the gates, and if they all pass, the
reviews. Findings go back to the builder for another round. Nothing is published
unless every gate and every reviewer passed the very commit that is pushed.
When they have, the job moves to `ready`; with `auto-publish: true` it goes on
to `publishing` instead. If the base branch moves before that, the job goes back
to its gates, up to three times. After that it is published as it is, and the
PR says so.

## Watching and steering

`factory tui` is the same binary, run in a terminal. It needs `BOB_API_KEY` and
shows the jobs live: their stages and tokens, then the open job's agent turns.
It embeds the engine, so the run it starts is its own.

In the jobs view, `r` starts a run and `s` stops it, the arrow keys choose a
job, `enter` opens it, `g` opens the ready gate, `m` the memory, and `q` quits.

The job view replays earlier steps from their JSONL transcripts
(`rounds/<n>/build.jsonl`, `tester.jsonl` and `review-<name>.jsonl`, and
`plan-events.jsonl` at the job's top), and shows a running step's model calls,
tool calls and tool results as they happen. While a step of that job runs, the
steer line is open: type a note and press `enter`, and it is queued for the
agent's next turn. A step takes one note at a time, and a note that arrives
after its last turn is not delivered: the view shows a line that says so.
Steering works only for a step that runs in that `tui`; a headless
`factory run` cannot be steered.

The ready gate (`g` on a job at `ready`) shows the diff from the checked base
commit, the gates of the round with the end of their output, and every review
of every round with its verdict. `p` publishes, as `factory publish` does, `r`
sends the job back to the builder with a note, and `d` drops it; each asks for a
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
    # These must pass before anyone sees a job. Each runs in a fresh checkout.
    # A model proposed them from reading the repo. None was run.
    gates:
      # from Taskfile.yml, task "build"
      - task build
      # from .github/workflows/ci.yml, job "lint"
      - task lint
    reviewers: [spec, concurrency, security]
    models: { manager: premium-shell, worker: premium-shell }
    limits: { rounds: 2, step-timeout: 45m, step-turns: 200 }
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
| `gates` | none, at least one is required | shell commands that must pass, run in this order; all run, even if one fails. Each is one line and not empty: put a multi-line command in a script |
| `reviewers` | `[spec, concurrency, security]` | who reviews; at least one |
| `protected` | none | paths a job may not change unless its approved plan names them; this adds to `.factory.yml`, `.factory/` and `.github/workflows/`, which are always protected |
| `gateway.profile` | `bob` | `bob` or `litellm`: which gateway, and with it the auth prefix, the path prefix and the fields the gateway rejects |
| `gateway.base` | the `bob` profile's own URL (`https://api.us-east.bob.ibm.com`); for `litellm` none, so `BOB_GATEWAY_URL` is used | the gateway's root URL, without a trailing slash |
| `gateway.user_agent` | the version of the `bob` on your `PATH`, or `bob-shell/2.1.0` | the `User-Agent` header |
| `models.manager` | none, it is required | the model that writes the plan and reads the gates that failed |
| `models.worker` | none, it is required | the model the builder runs on |
| `models.reviewer` | the manager's model | the model every reviewer runs on |
| `auto-publish` | `false` | whether a run opens the PR as soon as the gates and reviewers pass, without stopping at `ready` |
| `limits.rounds` | `2` | how many rounds there may be after the first |
| `limits.step-timeout` | `45m` | how long each agent step, and each gate, may take |
| `limits.step-turns` | `200` | how many model responses one agent step may take |

`bob` is the public Bob gateway: `apikey` authorization, paths under
`/inference/v1`, and the fields it rejects stripped from requests. `litellm` is
a LiteLLM deployment: `Bearer`, `/v1`, and no stripping. `litellm` has no default
URL, so set `gateway.base` or `BOB_GATEWAY_URL`. [api-probe.md](./api-probe.md)
has the evidence and the models each gateway served. Models are the gateway's
own model ids; `factory init --model` puts one in the manager and the worker.

A config from an older factory is refused by `plan`, `approve`, `run`, `rework`,
`publish` and `tui`, with one message that lists every change it needs:

- `language`: remove it. The factory works on any repo.
- `checks`: rename it to `gates`.
- `models.builder`: rename it to `models.worker`.
- `models.spec-writer` and `models.tester`: remove them. The manager's model
  does their work.
- `models.manager`: add it, if the file has none. It writes the plans and reads
  the gates that failed, which `models.reviewer`'s model did before, unless
  `models.spec-writer` or `models.tester` named another.
- `limits.step-tokens`, `limits.job-tokens`, `limits.step-cost` and
  `limits.job-cost`: remove them. The factory has no token limits.
- `protected`: if the file has `language` and no `protected`, add the list that
  the message gives. It is what that language protected before, but for
  `.factory.yml` and `.factory/`: `[Taskfile.yml, .golangci.yml]` for Go, and the
  package manager, linter and test runner files for JavaScript. Without it,
  those files are no longer protected.

For a repo file, the change must be committed and pushed to the base branch. A
job that was checked under an older config, the repo's or your local one, is
checked again before it is published, also when that config can no longer be
read, as one in the old format.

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
red today is allowed: the repo may not build yet. But every job must make every
gate pass, so until that gate is green, a job about something else gets stuck on
it. A later version lets a task's plan leave a red gate aside. Setting up the
rest can be an ordinary job: its plan names the task runner and linter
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
before it is reviewed or published. That uses no round. Adding or deleting the
file counts as an edit too.

To go back to the repo's config, have a `.factory.yml` on `origin`'s base branch
and delete the local `factory.yml`. Jobs that were checked with it go back to
their gates.

The agents, and the commands that they and the gates run, can read and write
the local directory like any of your files: the factory does not isolate them,
see [Limits and risks](#limits-and-risks). A job whose code changes the local
config while its gates run gets stuck, and says so: look at the files there
before you use `factory rework`. If it changes them earlier, for example while
the builder works, the factory does not notice, and the job is checked and
reviewed with what it wrote. Any other change, also after the gates or by an
agent of another job, is taken as yours: the job goes back to its gates, and is
checked and reviewed with it.

## Inside Bob

`factory skill` installs a skill that lets a Bob session drive the daily loop
for you. The session runs the commands, shows you the plans and the diff of a
job at `ready`, and waits for your explicit approval before it approves,
publishes or drops anything. It does nothing of that on its own.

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

The skill starts the long commands — `run`, `plan`, `init` — in the command
tool's background mode. The session watches them on their events and when you
ask, not on a poll loop.

## Stuck and rework

`factory show <id>` prints `stuck.md`: the stage, the reason and what you can do.
`factory rework <id>` renews the rounds, and queues the job.
A stuck job goes on from the step that failed. A job at `ready` goes back to the
builder with your note; one with an open PR also gets what the PR says. Where it
goes on depends on why:

| Because | Goes on at |
|---|---|
| no usable plan was written, or that ran out of time or turns | a new plan, with `factory plan`, which you approve |
| the rounds are used up, the builder says it is stuck, or it failed or ran out of time or turns | the builder |
| it changed a protected path | the builder; or name the path in the plan and approve that |
| a reviewer gave no usable verdict, or failed or ran out of time or turns | the reviews of the same commit; those that are done are kept |
| what the reviewers read was changed meanwhile | the reviews |
| the checked commit cannot be taken from the verify directory | the gates |
| the local config changed while the gates ran | the gates, once you have looked at the local config |
| the plan changed while the job was `ready` | `plan-ready`; `factory approve` is next, and nothing was pushed |
| the commit to publish could not be proven, even after its gates ran again | the gates |
| the push or the PR failed | publishing, if the branch is unchanged, else the gates |

Only the builder reads notes, so with a note a job goes back to the builder. If it
got stuck at its plan, the note goes to who writes that. You can also edit the
approved plan of a stuck job and `approve` it again.

## Limits and cost

Nothing stops on tokens. The factory counts them, as the gateway reports them on
every response: prompt and completion tokens, cache hits included. `COST` in the
status table and `TOKENS` in the `tui` are what the job has used in total: a
request that failed before it reported usage is not in it. `step-turns` bounds
how many model responses a step may take, `step-timeout` bounds its wall clock,
and `rounds` how many times the builder may go round. A builder that was stopped
starts afresh the next time, and is told that earlier work may exist.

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
because the gateway failed, since that may not be because of them.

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
- `rounds/<n>/`: what the builder said (`build.md`), findings, the output of the
  gates, the reviews, and the steps' transcripts (`build.jsonl`,
  `tester.jsonl`, `review-<name>.jsonl`)
- `agents/<name>/`: the agent's `memory.md` and the harness's `log.md`
- `clone/`, where the builder works, and `verify/`, where the factory checks

The memory that every job of the repo shares is under the repo's state
directory, beside the job directories: `memory/repo.md` and
`memory/learned.jsonl`.

`clone/`, `verify/` and `stuck.md` are removed once the PR is merged or closed, or
the job is dropped, and so is what your repo keeps of the job's branch under
`refs/factory/`. The rest is kept.

## Limits and risks

**There is no isolation.** The agents run unattended, as you, with your files,
your network and your logins. Their file tools stay inside the step's checkout,
symlinks included: a link that leads outside it is refused. They also refuse a
protected path unless the approved plan names it. But their `bash` tool runs any
command with your rights, and is not held to the checkout. A builder that writes
outside its clone through a command is not stopped. Protected paths, the fresh
checkout and the reviewers guard what is published. They do not guard your
machine, or any system that you can reach.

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
change tracked files, commit or switch branches: that fails the round.

**Symbolic links** that a job adds or changes must be relative, stay inside the
repo and have no `..` in them. Otherwise the round fails.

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
