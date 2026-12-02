# Local config for repos you don't own

## Why

The owner runs the factory on other teams' Go repos. They can create and push
branches there, but those teams will not accept a `.factory.yml` or
`.factory/reviewers/` in their repo. Today the factory refuses to work without
`.factory.yml` on `origin/<base>`.

## Goals

- A repo can be driven by a config that lives with the owner, outside the repo.
- What the config protects stays true: nothing a job changes can change its
  own checks, reviewers or protected paths, and nothing is published that was
  not checked and reviewed under the config in force.
- Repos that keep `.factory.yml` on `origin/<base>` work as today.

Non-goals: forks or PRs across repositories; sharing the local config with
others; merging a local and a repo config key by key.

## Approaches

1. **Local file per repo, wins when present (chosen).** Simple, and explicit:
   the file is the owner's.
2. Local file only as a fallback when origin has none. Rejected: a team adding
   its own `.factory.yml` later would silently change the owner's checks.
3. A `--config` flag on every command. Rejected: easy to forget on one command,
   and then `run` and `approve` disagree.

## Design

- **Where:** `${XDG_CONFIG_HOME:-~/.config}/factory/<repo-id>/factory.yml`,
  and reviewer files in `reviewers/<name>.md` next to it. `<repo-id>` is the
  same ID as the state directory.
- **Which wins:** the local file, whenever it exists. Custom reviewers then
  come only from the local `reviewers/`; built-in reviewers work as today.
  Every command that reads config says once which one it used.
- **Pinning:** with a repo config, a job is checked and reviewed against the
  config at `CheckedBase`, as today. With a local config, the check step
  records a hash of the config file and every reviewer file it uses
  (`Job.ConfigHash`). Reviews are saved with it. Before publishing, `prove()`
  requires the current local config to have that hash. If it changed, the job
  goes back to its checks, as for a base that moved. Switching between local
  and repo config counts as a change.
- **Base:** `base:` comes from the local file as from the repo file.
- **Protected paths:** unchanged. `.factory.yml` and `.factory/` stay always
  protected in the repo, which is harmless.
- **`factory init --local`:** runs the same tries and writes the local file
  (and its directory) instead of `.factory.yml`, never over an existing one,
  and says nothing needs committing.
- **`factory show`** names the config a job uses.
- **Docs:** `docs/factory.md` explains both modes and how to move between them.

## Left to the builder

The exact message wording, and how the hash covers several files (a hash over
their names and contents in order).
