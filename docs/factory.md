# The factory command line

`factory` takes feature requests for a Go or JavaScript (Node) repo. Bob writes
a spec for each one. You approve the spec. Then Bob builds it, the repo's own
checks run, other Bobs review the result, and a pull request is opened. You come
in twice: to approve the spec and to review the PR. In between, a job either
goes on by itself or gets stuck with a written reason.

Read [Limits and risks](#limits-and-risks) before the first run.

## Install

It is made for macOS. You need these on your `PATH`:

- Go 1.26 or later, and `git`. Git must be able to fetch from and push to
  `origin` without asking you anything. If your commits are signed, signing must
  work without asking you anything, too: otherwise the merges that the factory
  makes and the builder's commits wait for you, and fail after a time limit.
- `bob`, which is Bob Shell 2.1.0 or later.
- `gh`, logged in to the host of `origin`: `gh auth login --hostname <host>`.
  GitHub Enterprise works.
- Whatever your checks use, for example `task` or `golangci-lint`. For a
  JavaScript repo that is `node` and `npm`, and `pnpm` or `yarn` if the repo
  uses one.

In a checkout of this repository:

    go install ./cmd/factory

`spec` and `run` need a key for Bob in the environment variable `BOB_API_KEY`.
Do not put it in a repo, a Taskfile or a file that could be committed. This
reads it without showing it or leaving it in your shell history:

    read -rs BOB_API_KEY && export BOB_API_KEY

The factory gives the key only to Bob, which means also every command that Bob
runs, such as the tests and scripts that the builder runs. The factory's own
checks, git hooks, git and `gh` do not get it, and the factory does not store or
print it.

You can also drive the factory from inside a Bob session; see
[Inside Bob](#inside-bob).

## The daily loop

Start `factory` in the repo to work on. Any directory or linked worktree of it
will do.

    factory init                 write a starter .factory.yml, once per repo
    factory init --language L    the same, naming the language (go or javascript)
    factory init --local         or one of your own, outside the repo
    factory add "<feature>"      queue a feature
    factory spec                 have Bob write the spec of every queued job
    factory show <id>            read the job's files, spec first
    factory approve <id>...      approve specs
    factory reject <id> "<why>"  have the spec written again, with your reason
    factory run                  work through all approved jobs, oldest first
    factory status               list the jobs, and see which ones need you
    factory rework <id> ["note"] send a stuck job or an open PR for another pass
    factory drop <id>            give up on a job
    factory skill                install the skill that drives all this in Bob

A usual day:

1. `factory add "retry failed downloads"`, for each feature. Put `--` first if the
   text starts with a dash.
2. `factory spec`, then `factory show 1`. The spec is a file, and `show` prints
   its path. Edit it as you like: `approve` takes it as it is on disk. A spec with
   open questions that have no answer cannot be approved, so write the answers
   into it.
3. `factory approve 1`, then `factory run`, and do something else.
4. `factory status`. Review the PRs it lists, and merge them yourself.
5. If a PR needs work, comment on it and use `factory rework 1`, then
   `factory run`. The builder gets the review threads that are not resolved, the
   reviews, the conversation, the names of failed CI checks, and your note if you
   give one.

`run` ends when there is nothing left that it can work on. While it runs, the
other commands can be used on other jobs, and `run` picks up what you approve or
rework. Only one `run` at a time works on a repo.

`approve`, `rework`, `spec` and `run` fetch the base branch from `origin`.
`status` and `rework` ask `gh` about jobs that have a PR; if that fails, `status`
warns you and still prints the table. `init` runs your checks, which may use the
network. The other commands need no network. Commits are made with your git
name, e-mail address and signing settings.

`reject` is for a spec that nothing was built from yet. `drop` removes the job's
checkouts and keeps its other files. It does not touch a branch or PR at `origin`.

## Stages

| Stage | What it means | Needs you |
|---|---|---|
| `queued` | waits for its spec | |
| `spec` | the spec is being written | |
| `spec-ready` | the spec is written | approve spec |
| `approved`, `rework` | waits for `run` | |
| `building` | the builder works on it | |
| `checking` | the checks run | |
| `reviewing` | the reviewers read it | |
| `publishing` | it is pushed and the PR is opened | |
| `pr-open` | the PR is open | review PR |
| `stuck` | it cannot go on by itself | read stuck.md |
| `done`, `closed` | the PR was merged, or closed | |
| `dropped` | you gave up on it | |

If you change the spec after you approved it, what was checked and reviewed
stops counting. `run` sends the job back to `spec-ready` before its next step. A
job whose PR is open stays `pr-open` and says `approve spec (PR outdated)`.
Approve the changed spec, and the builder continues on the same branch. A job
that is still `approved`, which no run has started, you can approve again
straight away once its spec has changed.

`status` also finds out what became of the PRs: it sets a job to `done` or
`closed` when its PR was merged or closed, and removes its checkouts. On an open
PR that is not for the current spec, it leaves one comment that says the PR is
outdated and should not be merged.

A round is one pass of the builder, then the checks, and if they all pass, the
reviews. Findings go back to the builder for another round. Nothing is published
unless every check and every reviewer passed the very commit that is pushed. If
the base branch moves before that, the job goes back to its checks, up to three
times. After that it is published as it is, and the PR says so.

## .factory.yml

It is in the top directory of your repo. `factory init` writes one, with the
checks that pass today. It takes the language from `--language`, or from the
repo when that is clear: a `go.mod` and no `package.json` is Go, a
`package.json` and no `go.mod` is JavaScript. With both or neither it asks for
`--language`. For Go it tries `task build`, `task test`, `task lint` and
`task vuln`, as far as the Taskfile has them, or else `go build ./...`,
`go test -race ./...` and `go vet ./...`. A check that fails is written as a
comment, for you to decide. `init` runs the checks in your working tree and tells
you if they changed it. It never overwrites a `.factory.yml` and commits nothing.
For JavaScript, see [JavaScript repos](#javascript-repos).

The factory reads the file from `origin`'s base branch, so it counts once it is
committed and pushed there. Your working copy only says which branch is the base.
If it has no `.factory.yml`, the base is `origin`'s default branch as git knows
it, or else the branch you have checked out. Unknown keys are errors.

    language: go
    base: main
    checks: [task build, task test, task lint]
    reviewers: [spec, concurrency, security]
    limits: { rounds: 2, step-timeout: 45m, step-cost: 5, step-turns: 200, job-cost: 20 }
    protected: [.factory.yml, .factory/, Taskfile.yml, .golangci.yml]

| Key | Default | Meaning |
|---|---|---|
| `language` | none, it is required | `go` or `javascript`: picks the built-in reviewers and the default `protected` list |
| `base` | `main` | the branch that jobs start from and PRs go to |
| `checks` | none, at least one is required | shell commands that must pass, run in this order; all run, even if one fails |
| `reviewers` | `[spec, concurrency, security]` | who reviews; at least one |
| `protected` | for Go `[.factory.yml, .factory/, Taskfile.yml, .golangci.yml]`; for JavaScript see below | paths a job may not change unless its approved spec names them; your list replaces this one |
| `limits.rounds` | `2` | how many rounds there may be after the first |
| `limits.step-timeout` | `45m` | how long each call of Bob, and each check, may take |
| `limits.step-cost` | `5` | what each call of Bob may spend, or `unlimited` |
| `limits.step-turns` | `200` | how many turns each call of Bob may take |
| `limits.job-cost` | `20` | what a job may spend per approval or rework, or `unlimited` |

An entry of `protected` is an exact path, a directory if it ends in `/`, or a
pattern if it has `*`, `?` or `[`. A `*` does not match `/`, and upper and lower
case make no difference. An entry that starts with `**/` is a pattern of a file
name, without `/`, and matches that name in any directory: `**/eslint.config.*`
protects `eslint.config.ts` and `src/eslint.config.js`. Quote it in YAML.
`**` is allowed only there, at the start: anywhere else it is an error.
`.factory.yml` and `.factory/` are always protected. If your Taskfile or linter
configuration has another name, list that: a job that can change it can weaken
its own checks. `init` adds those it finds.

To add a reviewer, write its instructions in `.factory/reviewers/<name>.md`, and
list the name. A name is lower-case letters, digits and dashes, and starts with a
letter. A file named like one of the three built-in reviewers replaces it. These
files, too, count once they are on `origin`'s base branch. Reviewers can read the
repo, but Bob gives them no tools to edit or to run commands.

A config without `language` is refused by every command that reads it: `spec`,
`approve`, `run` and `rework`. A `.factory.yml` or local `factory.yml` written
before the key existed needs `language: go` added, and for a repo file that
change must be committed and pushed to the base branch. A job that was checked
under such an older file is checked again before it is published.

## JavaScript repos

With `language: javascript`, `factory init` suggests these checks, only for
tools the repo has, in this order:

- the install, by the lockfile: `pnpm install --frozen-lockfile --ignore-scripts`
  (`pnpm-lock.yaml`), `yarn install --immutable --mode=skip-build` (`yarn.lock`
  with Yarn 3 or later), `yarn install --immutable --skip-builds` (Yarn 2,
  which has no `--mode`) or `yarn install --frozen-lockfile --ignore-scripts`
  (Yarn 1), `npm ci --ignore-scripts` (`package-lock.json` or
  `npm-shrinkwrap.json`), or `npm install --ignore-scripts` without a lockfile,
  which `init` advises you to commit. With several lockfiles it takes the first
  in that order and says so. The install comes first: the checks run in a fresh
  checkout without `node_modules`, one after the other, so every round installs
  again and needs the network or a cache. The checks expect `node_modules`: with
  Yarn 2 or later, set `nodeLinker: node-modules` in `.yarnrc.yml`. Without it
  Yarn uses Plug'n'Play, which makes no `node_modules`, and `init` says so.
- the linter: `./node_modules/.bin/eslint .`, if eslint is a dependency. It
  runs before the tests, so that code the tests run cannot change its config
  first.
- the tests: `./node_modules/.bin/vitest run --allowOnly=false`,
  `./node_modules/.bin/jest --ci` or `./node_modules/.bin/mocha --forbid-only`,
  by what the dependencies have, or else `node --test`. With vitest and mocha a
  test marked `only` fails the check, so a job cannot skip the other tests
  that way. jest has no such option: a `.only` is for the reviewers to see.

`init` tells Yarn 2 from Yarn 3 by the `packageManager` field of `package.json`.
If only `yarn.lock` or `.yarnrc.yml` says the Yarn is 2 or later, `init`
suggests `--mode=skip-build`, which Yarn 2 refuses. Change it to
`--skip-builds` if you use Yarn 2.

No check runs a script of `package.json` (`npm test`, `npm run ...`), because a
job can change that file and with it what the script does. For the same reason
the install runs no lifecycle scripts, of the repo or of a dependency: no
`preinstall`, `install`, `postinstall` or `prepare`. With Yarn 2 or later, some
dependencies still run code when Yarn fetches them, such as `exec:` and git
dependencies. The reviewers must catch such a change.

A dependency that needs its build scripts, such as one that compiles native
code, then needs a check of its own after the install, which you add. It runs
only that package's scripts: `npm rebuild <package>` with npm and with Yarn 1,
`pnpm rebuild <package>` with pnpm, and `yarn rebuild <package>` with Yarn 2
or later. The package manager finds that package through `package.json`, which
a job can change, so the reviewers look at such changes.

The tools run from `node_modules/.bin`, where the install puts them. A tool
that is not installed fails the check: nothing downloads it. The checks do not
use `npx`. If the repo's own `package.json` has a `bin` of the tool's name, npx
installs and runs that instead, with its lifecycle scripts, even with
`--no-install`.

`node --test` passes when it finds no tests. If `init` falls back to it and
`package.json` has a `test` script that is not `node --test`, `init` prints
that script, without running it. Add a check that runs that test runner
directly, as `./node_modules/.bin/<runner>`.

Some runners need more than `init` suggests. jest with native ES modules needs
`NODE_OPTIONS=--experimental-vm-modules` in front of the check; `init` puts it
there when the `test` script of `package.json` has that flag, and you add it
otherwise. Other settings of that script, such as `NODE_ENV` or coverage, are
not copied: add them to the check if your tests need them. mocha reads
only `./test` by default, not its subdirectories: give it the files, or set
`spec` in `.mocharc*`. A check like that fails when `init` tries it, so you see
it.

`init` tries the checks in your working tree, and for JavaScript that means the
install too. `npm ci` deletes and replaces `node_modules`, so packages you added
with `npm link` are gone. The install runs no lifecycle scripts there either,
so a native dependency stays unbuilt in your working tree until you install
again yourself. If the install fails, `init` does not try the checks that need
it, and writes them as comments: with the `node_modules` you have, they could
pass today and fail in every fresh checkout.

The default `protected` list for JavaScript is `.factory.yml`, `.factory/`,
what the package managers read (`.npmrc`, `.yarnrc`, `.yarnrc.yml`, Yarn's
`.yarn/releases/` and `.yarn/plugins/`, `.pnpmfile.*`, `pnpm-workspace.yaml`),
the configuration files of eslint, vitest, vite, jest and mocha with every
extension and in any directory, and `node_modules/`:

    [.factory.yml, .factory/, .npmrc, .yarnrc, .yarnrc.yml, .yarn/releases/,
     .yarn/plugins/, .pnpmfile.*, pnpm-workspace.yaml, "**/eslint.config.*",
     "**/.eslintrc*", "**/.eslintignore", "**/vitest.config.*",
     "**/vitest.workspace.*", "**/vite.config.*", "**/jest.config.*",
     "**/.mocharc*", node_modules/]

A package manager runs code from some of these files even when the install
runs no lifecycle scripts. A tool may prefer a file with another extension,
such as `vitest.config.ts` over `vitest.config.js`, or read one in a
subdirectory, so all of them count. pnpm and Yarn may keep a `node_modules`
that is committed, and the checks run the tools from it, so a job may not add
one; a repo that keeps its `node_modules` in git needs the spec to name it.
`package.json` and the lockfiles are not on the list, so a job can add and
change dependencies; the reviewers and you see that in the diff. pnpm writes
some dependency changes to `pnpm-workspace.yaml`, such as a catalog or the
packages that pnpm 10 may build. A job that makes such a change needs its spec
to name that file under its protected paths.

Some gaps only the reviewers and you can see in the diff:

- A tool configured inside `package.json` (a `jest`, `mocha`, `eslintConfig`
  or `eslintIgnore` key) can be changed by a job. `init` warns about a key it
  finds, and you should move that configuration to its own file. A job can
  also add such a key later, and some tools merge it with their own file, as
  mocha does. ESLint 8 also reads `eslintConfig` from a `package.json` in a
  subdirectory.
- Files that a protected config imports or names are not protected, such as
  `./eslint/rules.js` or the `setupFiles` of vitest and jest. Name them in
  `protected` if they matter.
- A job can replace a tool through the dependencies: a `file:`, `link:` or
  git dependency of the tool's name, or a workspace package with a `bin` of
  that name. A `node_modules` in a workspace package is not protected either;
  the checks run the tools of the top one.

The checks use the `node` on your `PATH`; `.nvmrc` and similar are not read.
The checks install without lifecycle scripts, but Bob may install with them
while it builds, with your rights, as everything it runs does (see
[Limits and risks](#limits-and-risks)). TypeScript is not handled specially;
add a `tsc` check yourself if you want one. The built-in reviewers for
JavaScript look at async code, the event loop, timeouts, request and query
injection, changes that replace a tool the checks run, and the other risks of
a Node backend.

## New repos

Create the repo with a remote named `origin`, a `go.mod` and one package that
compiles. Run `factory init`, then commit and push. Setting up the rest can be an
ordinary job: its spec names the Taskfile and linter configuration it adds under
its protected paths, with a reason for each. Until then the checks are the plain
`go` ones. Update `checks` afterwards.

For JavaScript, the repo needs a `package.json` and a lockfile, and `node` and
`npm` on your `PATH`. `npm install` makes the lockfile. Until a job adds a test
runner and eslint, the checks are the install and `node --test`, which passes
without tests. That job's spec names the configuration files it adds under its
protected paths. Update `checks` afterwards.

## Repos you cannot add files to

If a repo is not yours and its team will not take a `.factory.yml` or
`.factory/reviewers/`, keep the config yourself, outside the repo:

    ~/.config/factory/<repo>/factory.yml
    ~/.config/factory/<repo>/reviewers/<name>.md

If `XDG_CONFIG_HOME` is set to an absolute path, it is
`$XDG_CONFIG_HOME/factory/<repo>/` instead. `<repo>` is the same as in the
directory of the jobs, see [Where files are](#where-files-are).

`factory init --local` writes that `factory.yml`, as `init` writes a
`.factory.yml`: it tries the same checks and never overwrites a file. It makes
the directory if there is none, readable only by you. Nothing needs committing.

The file has the keys of a `.factory.yml`, `base` among them. As long as it is
there, it wins: the factory reads nothing of the repo's `.factory.yml` or
`.factory/reviewers/`, on `origin` or in your working copy. A reviewer that is
not built in needs its file in the local `reviewers/`. A command that uses the
file says `using config <path>` once, before the first thing it reports on
standard output. A command that reports nothing does not say it.
`factory show <id>` ends with the config that jobs use now, or with
`config: unknown (<why>)` if that cannot be told. `.factory.yml` and `.factory/`
stay protected paths in the repo.

An edit counts at once, without a commit. A job whose checks passed with another
version of the file, or of a reviewer file that the file lists, goes back to its checks
before it is reviewed or published. That uses no round. Adding or deleting the
file counts as an edit too.

To go back to the repo's config, have a `.factory.yml` on `origin`'s base branch
and delete the local `factory.yml`. Jobs that were checked with it go back to
their checks.

Bob, and the commands that it and the checks run, can read and write the local
directory like any of your files: the factory does not isolate them, see
[Limits and risks](#limits-and-risks). A job whose code changes the local config
while its checks run gets stuck, and says so: look at the files there before you
use `factory rework`. If it changes them earlier, for example while the builder
works, the factory does not notice, and the job is checked and reviewed with
what it wrote. Any other change, also after the checks or by the Bob of another
job, is taken as yours: the job goes back to its checks, and is checked and
reviewed with it.

## Inside Bob

`factory skill` installs a skill that lets a Bob session drive the daily loop
for you. The session runs the commands, shows you the specs, and waits for your
explicit approval before it builds anything. It does not approve anything on
its own.

`factory skill` writes `~/.bob/skills/factory/SKILL.md`. It never overwrites
what is there: to update, remove the directory and run `factory skill` again.
Bob loads the skill in its next task, not the one running when you install it.

`spec` and `run` need `BOB_API_KEY`, and that means in Bob's environment. A key
that Bob stores for you with `/login` stays in Bob's settings and never reaches
the commands a session runs. Start Bob with the key exported:

    read -rs BOB_API_KEY && export BOB_API_KEY && bob

A repo that has its own `.bob/skills/factory/` shadows the global skill there:
Bob loads that one instead, whatever it says. It is in the repo, so you see
what it changes in a diff.

The skill starts the long commands — `run`, `spec`, `init` — in the command
tool's background mode. The session watches them on their events and when you
ask, not on a poll loop.

## Stuck and rework

`factory show <id>` prints `stuck.md`: the stage, the reason and what you can do.
`factory rework <id>` renews the rounds and the cost budget, and queues the job.
Where it goes on depends on why it got stuck:

| Stuck because | Goes on at |
|---|---|
| no usable spec was written, or that ran out of time, cost or turns | a new spec, with `factory spec`, which you approve |
| the rounds are used up, the builder says it is stuck, or it failed or ran out of time, cost or turns | the builder |
| it changed a protected path | the builder; or name the path in the spec and approve that |
| a reviewer gave no usable verdict, or failed or ran out of time, cost or turns | the reviews of the same commit; those that are done are kept |
| what the reviewers read was changed meanwhile | the reviews |
| the checked commit cannot be taken from the verify directory | the checks |
| the local config changed while the checks ran | the checks, once you have looked at the local config |
| the commit to publish could not be proven, even after its checks ran again | the checks |
| the push or the PR failed | publishing, if the branch is unchanged, else the checks |

Only the builder reads notes, so with a note a job goes back to the builder. If it
got stuck at its spec, the note goes to who writes that. You can also edit the
approved spec of a stuck job and `approve` it again.

## Limits and cost

Costs are in Bob's own units. A limit is not exact: Bob tests it between turns, so
a step may overspend by one turn. Before each step the factory looks at what is
left for the job, and a step gets no more than that. Reviewers run at the same
time and share it equally. A job that has nothing left is stuck. `COST` in the
table is what the job has cost in total, as far as Bob reported it: a run of Bob
that was stopped before it reported is not in it. A builder stopped like that
starts afresh the next time, and is told that earlier work may exist.

`step-cost: unlimited` and `job-cost: unlimited` lift the cost limits, for when
Bob's credit is not yours to save. They stand for 1,000,000,000 units, which Bob
gets as an ordinary limit, never as 0 (which Bob reads as no cap). The turn,
time and round limits still apply: they stop a step or a job that goes nowhere.
When the credit itself runs out, Bob fails and the run halts.

If Bob fails, a step is tried once more. What is not a job's fault halts the whole
run and leaves every job as it was: no key or credit, no network, a `gh` login
that has expired, a push or PR that fails on this machine and not at `origin` or
GitHub, as on a full disk. The run also halts when two jobs in a row got stuck
because Bob failed, since that may not be because of them.

| Exit code | Meaning |
|---|---|
| 0 | success; that a job got stuck is no error of `run` or `spec` |
| 1 | error, or you stopped the command |
| 2 | wrong arguments |
| 3 | `spec` or `run` without `BOB_API_KEY`, or a run that halted; one line says what to fix |

## Where files are

A job is in `~/.local/state/factory/<repo>/<id>/`, or, if `XDG_STATE_HOME` is set,
in `$XDG_STATE_HOME/factory/<repo>/<id>/`. `<repo>` comes from the URL of `origin`.
Nothing of a job is written into your working tree, index or branches. The job's
directory has:

- `job.json`, `spec.md`, earlier specs that you rejected, and `stuck.md`
- `rounds/<n>/`: what the builder said, findings, the output of the checks, the
  reviews and Bob's logs
- `clone/`, where the builder works, and `verify/`, where the factory checks

`clone/`, `verify/` and `stuck.md` are removed once the PR is merged or closed, or
the job is dropped, and so is what your repo keeps of the job's branch under
`refs/factory/`. The rest is kept.

## Limits and risks

**There is no isolation.** Bob runs unattended, as you, with your files, your
network and your logins. It approves its own commands, and Bob's
`--command-security` is the only guard. A builder that writes outside its clone is
not stopped. Protected paths, the fresh checkout and the reviewers guard what is
published. They do not guard your machine, or any system that you can reach.

**Checks run with your permissions, too.** They are commands of your repo, and they
run code that Bob wrote. Committed code or a check that reads or writes outside
its checkout is not stopped either: that is in the diff, which the reviewers and
you read.

**Checks start in a fresh checkout** of the job's commit with the base branch
merged in, and what others pushed to the job's branch. It has no ignored and no generated files, so checks must fetch and
generate what they need. They must not change tracked files, commit or switch
branches: that fails the round.

**Symbolic links** that a job adds or changes must be relative, stay inside the
repo and have no `..` in them. Otherwise the round fails.

**Submodules:** work that is only inside a submodule is not part of the job. Only
the commit that the repo records counts, so a submodule whose recorded commit was
not updated is checked at the old one. The fresh checkout does not fetch
submodules: a check that needs one has to do that itself.

**Git hooks:** the clones are made without your git template, so your hooks and
excludes are not in them. Your own `pre-push` hook does run when the factory
pushes, in a temporary worktree.

**Never merged, never forced:** the factory does not merge PRs, and it does not
force-push. If someone else pushes to a job's branch, for example with GitHub's
"Update branch" or a fixup commit, the factory merges that in as it merges the
base branch, and checks and reviews the result like the rest: a protected path
that it changes, or a conflict, counts as the job's. A push that finds such a
commit at `origin` sends the job back to its checks first. Publishing gets stuck if
`origin` has a push URL that is another repository than its fetch URL.

**CI:** the factory does not wait for it. If it fails, use `rework`.

**Stopping:** a `run` that you stop with Ctrl-C, or by closing its terminal, ends
what it started and leaves its job where it is. If it is killed, Bob, a check or a
push it started may run on, Bob within its cost and turn limits, until the next
`run` ends them, or `drop`, or `status` when it finds the job's PR merged or
closed. The next `run` continues the job.
