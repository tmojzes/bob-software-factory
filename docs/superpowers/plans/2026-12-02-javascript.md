# JavaScript Support Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** The factory works on JavaScript (Node) repos as well as Go repos, with the language named explicitly in every config.

**Architecture:** `config` gets a required `language` (`go` or `javascript`) that also picks the default protected list; `review` keeps built-in reviewers per language; the engine passes the language through. `factory init` takes `--language` or detects it when unambiguous, and suggests JavaScript checks that call the tools directly.

**Tech Stack:** Go 1.26, stdlib, go.yaml.in/yaml/v3.

**Spec:** docs/superpowers/specs/2026-12-02-javascript-design.md

## Global Constraints

- Module `github.com/tmojzes/bob-software-factory`, `go 1.26.0`; only stdlib, `go.yaml.in/yaml/v3`, `golang.org/x/sync`.
- `language:` is required in `.factory.yml` and in the local `factory.yml`: exactly `go` or `javascript`. Missing or other: an error naming the file and saying to add `language: go` or `language: javascript`. Breaking change, approved by the owner.
- Go behaviour (checks, protected defaults, reviewer texts) is unchanged once `language: go` is set.
- No JavaScript check uses a `package.json` script (`npm run`, `npm test`, `yarn <script>`). Tools run through `npx --no-install`, or `node --test`.
- Not in scope: TypeScript, front-end, monorepos/workspaces, Node version selection.
- No test calls real Bob, real `gh`, real `npm`/`npx`/`node`, or the network. `go test -race ./...` passes; `golangci-lint run ./...` reports 0 issues.
- Nothing repo-, company- or person-specific in code, tests or docs (public repo). No attribution or session lines in commit messages.

## Review Focus

1. An existing config without `language:` (repo or local): every command that reads config fails with one clear line naming the file and the fix; no job changes stage.
2. A JavaScript repo whose test runner is configured inside `package.json` (`jest`, `mocha`, `eslintConfig` keys): `init` warns, naming the key and the file to move it to.
3. A repo with both `go.mod` and `package.json`, or neither: `init` without `--language` fails asking for it; with `--language` it proceeds.
4. A repo with several lockfiles: `init` picks by a fixed order (pnpm, yarn, npm) and says which it used.
5. `language: javascript` with a repo reviewer file `.factory/reviewers/spec.md`: the repo file still replaces the built-in, as for Go.

---

### Task 1: Required language, per-language defaults and reviewers

**Files:**
- Modify: `internal/config/config.go`, `internal/review/review.go`, move `internal/review/builtin/*.md` to `internal/review/builtin/go/`, create `internal/review/builtin/javascript/{spec,concurrency,security}.md`, `internal/engine/{publishstep,reviewstep}.go` (pass the language), every test fixture and test config that has no `language:` (engine, cli, config, review, e2e).
- Test: `internal/config/config_test.go`, `internal/review/review_test.go`, `internal/engine/localconfig_test.go` or a new engine test file.

**Interfaces:**
- Produces:
  - `config.Go = "go"`, `config.JavaScript = "javascript"`; `config.Config.Language string`.
  - `config.DefaultProtected(language string) []string`: Go: `.factory.yml`, `.factory/`, `Taskfile.yml`, `.golangci.yml` (as today). JavaScript: `.factory.yml`, `.factory/`, `.npmrc`, `.yarnrc.yml`, `eslint.config.js`, `eslint.config.mjs`, `eslint.config.cjs`, `.eslintrc.js`, `.eslintrc.cjs`, `.eslintrc.json`, `.eslintrc.yml`, `.eslintrc.yaml`, `.eslintrc`, `vitest.config.js`, `vitest.config.mjs`, `vitest.config.cjs`, `vite.config.js`, `vite.config.mjs`, `vite.config.cjs`, `jest.config.js`, `jest.config.mjs`, `jest.config.cjs`, `jest.config.json`, `.mocharc.js`, `.mocharc.cjs`, `.mocharc.json`, `.mocharc.yml`, `.mocharc.yaml`, `.mocharc.jsonc`. `Parse` uses it when `protected` is absent. `package.json` and lockfiles are never on it.
  - `review.Load(ctx context.Context, files Files, language string, names []string) ([]Reviewer, error)`: built-ins from `builtin/<language>/<name>.md`; a repo or local file still replaces a built-in of the same name.
- [ ] **Step 1: Write failing tests:**
  - `TestLanguageRequired`: missing `language` → error containing `language` and `language: go`; `language: rust` → error; `language: go` and `language: javascript` parse; `ParseFile` errors name the path.
  - `TestDefaultProtectedPerLanguage`: Go list equals today's; JavaScript list as above, without `package.json` or any lockfile; an explicit `protected:` replaces either.
  - `TestBuiltinReviewersPerLanguage`: for both languages, `spec`, `concurrency`, `security` load and differ between languages for `concurrency` and `security`; Go texts are byte-identical to today's files; a file reviewer replaces the JavaScript built-in.
  - Engine: `TestConfigWithoutLanguage`: origin's `.factory.yml` without `language:` → `Run` and `Approve` fail with that error; job stages unchanged. Same for a local config.
  - Engine: `TestJavaScriptReviewers`: `language: javascript` → the concurrency reviewer's prompt contains the JavaScript text.
- [ ] **Step 2: Run** `go test ./internal/config ./internal/review ./internal/engine -run 'Language|DefaultProtected|BuiltinReviewers|ConfigWithoutLanguage|JavaScriptReviewers'`. Expected: FAIL.
- [ ] **Step 3: Implement.** Write the JavaScript reviewer texts in the style of the Go ones, covering exactly the points in the design ("Reviewers"). Add `language: go` to every existing test config and fixture.
- [ ] **Step 4: Run** `gofmt -l .`, `go vet ./...`, `golangci-lint run ./...`, and `go test -race -count=1 -timeout 45m ./...` (split by package or test name if it does not fit one call). Expected: clean, 0 issues, PASS.
- [ ] **Step 5: Commit** `feat!: require the language in every config`.

### Task 2: `factory init` for JavaScript, and docs

**Files:**
- Modify: `internal/cli/initcmd.go`, `internal/cli/cli.go` (the `--language` flag), `docs/factory.md`, `README.md` (one sentence)
- Test: `internal/cli/init_test.go`, `internal/cli/cli_test.go`

**Interfaces:**
- Consumes: `config.Go`, `config.JavaScript`, `config.DefaultProtected`, `config.Config.Language`.
- Produces: `factory init [--local] [--language go|javascript]`; `func detectLanguage(dir string) (string, error)` in `internal/cli`.
- [ ] **Step 1: Write failing tests** (fake `npm`, `npx`, `pnpm`, `yarn`, `node` scripts on `PATH` that record their arguments and exit 0 or 1 as the test wants; never the real tools):
  - `TestDetectLanguage`: `go.mod` only → `go`; `package.json` only → `javascript`; both or neither → error naming `--language`.
  - `TestInitWritesLanguage`: Go repo → file has `language: go` and today's Go checks; `--language javascript` in a mixed repo → `language: javascript`.
  - `TestInitJavaScriptChecks`, table:
    - `package-lock.json` + vitest + eslint in devDependencies → `npm ci`, `npx --no-install vitest run`, `npx --no-install eslint .`, in that order;
    - `pnpm-lock.yaml` + jest → `pnpm install --frozen-lockfile`, `npx --no-install jest --ci`;
    - `yarn.lock` with `.yarnrc.yml` (or `packageManager: "yarn@4..."`) + mocha → `yarn install --immutable`, `npx --no-install mocha`;
    - `yarn.lock` without either → `yarn install --frozen-lockfile`;
    - no lockfile, no runner → `npm install`, `node --test`, and the output advises committing a lockfile;
    - several lockfiles → the first of pnpm, yarn, npm, named in the output.
    - Each case: every suggested check is tried once, a failing one is written commented out with its exit status (as for Go), and no check contains `npm run`, `npm test` or `yarn test`.
  - `TestInitJavaScriptProtects`: existing `eslint.config.mjs` and `vitest.config.js` → present in `protected` (from the default list); a protected list never contains `package.json`.
  - `TestInitWarnsConfigInPackageJSON`: `package.json` with a `jest` key → a warning naming `jest` and `jest.config.js`; same for `mocha` (`.mocharc.json`) and `eslintConfig` (`eslint.config.js`).
  - `TestInitLanguageFlag`: `--language rust` → exit 2 with usage; `--language` with `--local` works.
- [ ] **Step 2: Run** `go test ./internal/cli -run 'DetectLanguage|InitWritesLanguage|InitJavaScript|InitWarns|InitLanguageFlag'`. Expected: FAIL.
- [ ] **Step 3: Implement.** `init` writes `language:` as the first key after the header. Docs: `language` is required, with an upgrade note ("add `language: go` to an existing `.factory.yml` or local config"); a JavaScript section with everything the design's "Docs" lists; the command list shows `--language`.
- [ ] **Step 4: Run** `gofmt -l .`, `go vet ./...`, `golangci-lint run ./...`, `go test -race -count=1 -timeout 45m ./...` (split if needed). Expected: clean, 0 issues, PASS.
- [ ] **Step 5: Commit** `feat: factory init for JavaScript repos`.
