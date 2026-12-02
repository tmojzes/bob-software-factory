# JavaScript (Node) projects

## Why

The owner wants to run the factory on Node projects written in JavaScript, not
only on Go repos. The engine is not Go-specific (git, verify, checks as shell
commands, reviews, publishing). What is Go-specific is what `factory init`
suggests, the default protected paths and the built-in reviewers.

## Goals

- `factory init` in a JavaScript repo writes a config whose checks pass today
  and that a job cannot weaken by editing `package.json`.
- The built-in reviewers review JavaScript as well as they review Go.
- Go repos behave as today once their config names the language.

Non-goals: TypeScript (no `tsc`, no `.ts` rules); front-end apps and browsers;
monorepos and workspaces; choosing the Node version (`.nvmrc` and similar are
not honoured: the checks use the `node` on the owner's `PATH`); isolating
install scripts (no isolation, by the owner's earlier choice).

## Approaches

The owner decided how the checks may be weakened:

1. Protect `package.json`. Rejected: adding a dependency would need the spec to
   name it, which interrupts ordinary work.
2. **Leave `package.json` unprotected; the checks call the tools directly,
   never `npm run` or `npm test`, and the tools' config files are protected
   (chosen).** A job can add and change dependencies; a changed tool version
   is visible in the diff the reviewers and the owner read.

## Design

### Language

- `.factory.yml` (and the local config) get a required `language:` key,
  `go` or `javascript`. A config without it, or with any other value, is an
  error that says to add `language: go` or `language: javascript`. This is a
  breaking change, chosen by the owner: every existing config, such as the one
  already on a repo's base branch, must get the line before the factory runs
  there again.
- `language` selects the built-in reviewers (below). Nothing else in the
  engine reads it.

### `factory init`

- `factory init --language go|javascript` names the language. Without the
  flag, `init` takes it from the repo only when that is unambiguous: a `go.mod`
  at the top and no `package.json` is `go`; a `package.json` and no `go.mod` is
  `javascript`. Both, or neither, is an error that asks for `--language`.
  `init` always writes the `language:` line.
- Checks it suggests for JavaScript, each tried once as today. Only those whose
  tool is in the repo are suggested:
  - install, from the lockfile: `npm ci` (package-lock.json),
    `pnpm install --frozen-lockfile` (pnpm-lock.yaml),
    `yarn install --immutable` (yarn.lock, Yarn 2+) or
    `yarn install --frozen-lockfile` (yarn.lock, Yarn 1). Without a lockfile,
    `npm install`, and the output advises committing a lockfile.
  - tests, by the runner in `devDependencies`/`dependencies`:
    `npx --no-install vitest run`, `npx --no-install jest --ci`,
    `npx --no-install mocha`; with none of them, `node --test`.
  - lint: `npx --no-install eslint .`, if eslint is a dependency.
  - The install comes first, because the checks run in a fresh checkout with no
    `node_modules`, and all checks share that checkout in order.
  - `npx --no-install` makes a missing tool fail instead of downloading one.
- No check uses a `package.json` script, since a job can rewrite those.

### Protected paths

- The JavaScript default list: `.factory.yml`, `.factory/`, `.npmrc`,
  `.yarnrc.yml`, the eslint configs (`eslint.config.*`, `.eslintrc*`), the test
  runner configs (`vitest.config.*`, `vite.config.*`, `jest.config.*`,
  `.mocharc*`). `package.json` and the lockfile are not on it, so a job can
  change dependencies. `init` adds the files it finds, as it does for the
  Taskfile today. Go's default list is unchanged.
- A tool configured inside `package.json` (a `jest`, `mocha` or `eslintConfig`
  key) is a gap: the job could change it. `init` warns when it finds one and
  says to move it to a file. The docs state the gap.

### Reviewers

- Built-in reviewers become per language: `builtin/go/<name>.md` (today's text)
  and `builtin/javascript/<name>.md`, with the same names `spec`,
  `concurrency` and `security`, so the default reviewer list is the same.
  Repo and local reviewer files still replace a built-in of the same name.
- `spec` is the same text for both.
- JavaScript `concurrency`: unhandled promise rejections, a missing `await`,
  work that runs in sequence and should not (or the reverse), the event loop
  blocked by synchronous file, crypto or child process calls, timeouts on every
  `fetch` and remote call (`AbortSignal`), timers, listeners and streams that
  outlive their use, backpressure.
- JavaScript `security`: secrets in code and logs, command injection through
  `child_process`, path traversal, prototype pollution, unsafe `eval`/`Function`,
  `new` dependencies and install scripts, permissions of files written.

### Docs

`docs/factory.md` documents `language` as required (with the upgrade note
for existing configs) and gets a JavaScript section: what `init` suggests and why no
check uses `package.json` scripts, the protected list, the config-in-
`package.json` gap, that every check round reinstalls (network or a cache
needed), that install scripts run with the owner's rights, and the Node version
on `PATH`.

## To confirm with real Bob (owner's acceptance run)

That Bob's `--command-security` lets the builder run `npm install` and `npx`,
and that a JavaScript job goes from `add` to a PR the owner would merge.

## Left to the builder

The exact reviewer wording, how Yarn 1 and Yarn 2+ are told apart (the
`packageManager` field, `.yarnrc.yml`), and message wording.
