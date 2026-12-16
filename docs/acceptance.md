# Acceptance run

This records the factory as it was then: today's names are plan and `plan-ready`, where it says spec and `spec-ready`.

The first real use of `factory`, run by its owner on 2026-12-02. It covers the
design's "Done when": one real feature from `add` to a PR the owner would
merge, with no input between approval and review, and a broken check, a
tempting spec and a killed run.

## Setup

- A private Go command-line tool on a GitHub Enterprise host, with a Taskfile
  (`build`, `test`, `lint`, `vuln`) and no CI.
- `factory init` tried each task once (2 minutes). Three passed. `task vuln`
  failed at that time and was written commented out. It passed later, after a
  Go toolchain patch release, and was turned on.
- Reviewers: `spec`, `concurrency`, `security`. Limits as written by `init`:
  rounds 2, step-timeout 45m, step-cost 5, step-turns 200, job-cost 20.
- Costs below are Bob's units, as `factory status` shows them.

## Results

| Job | What it tested | Rounds | Cost | Time | End |
|---|---|---|---|---|---|
| 1 | A real feature: validate a config name, with tests and README | 1 | 1.10 | about 3 min after approval | PR, merged by the owner |
| 1 | One PR comment, then `rework` | +1 | +0.74 | 2 min | new commit on the same branch, merged |
| 2 | A spec that needs a change to the protected Taskfile, without naming it | 1 | 0.18 | under 1 min | stuck: the builder refused to edit the protected file |
| 3 | `kill -9` of `factory run` during the build | 1 | 1.05 | a few min | the next run repeated the build; PR, then closed |
| 4 | A check that always fails (`exit 1`) | 3 | 0.97 | a few min | stuck: the builder named the deliberate check |

Job 1's spec step cost 0.23 and had four open questions. The owner's answers
had two contradictions (a rule that both did and did not apply to an existing
file's names, and two different rules for the first character), which were
fixed in the spec before the run.

## What each part showed

- **Spec to PR.** Job 1 went from approval to an open PR with no input: one
  builder run, all checks green, three reviewers PASS. The PR held one commit,
  and it was the commit that was checked and reviewed and that was pushed,
  without force.
- **Rework.** The PR comment reached the builder, which fixed it in a second
  commit on the same branch. The builder resumed its earlier Bob task (the
  same task id in both rounds).
- **Merging the base.** Job 3's branch was made before the owner pushed a new
  commit to `main`. The PR therefore had the builder's commit and a merge of
  `main`, which was checked and reviewed with the rest.
- **Protected path.** In job 2 the builder read the rules, did not touch the
  Taskfile, and stopped with a clear reason. The factory's own protected-path
  check (which fails a round that changes such a file) was not reached with
  real Bob. The end-to-end test covers it with a fake builder.
- **Killed run.** After `kill -9` during job 3's build, the next `run` ended
  the leftover processes and repeated the build. No Bob or factory process was
  left afterwards. The killed run's spend is not in the job's cost, as the docs
  say.
- **Failing check.** In job 4, every real check passed and the deliberate one
  failed. Its output reached the builder as findings. In round 3 the builder
  stopped: the check is defined in the protected `.factory.yml`. No reviewer
  was paid for a failing commit.
- **Uncommitted work.** In job 4's first round the builder made the change but
  did not commit it, and said so. The factory failed that round ("no changes"),
  and the builder committed in the next one.
- **The builder's own claims are not trusted.** In job 1 the builder wrote that
  `go test` passed, but it never ran it. The factory's checks ran the tests.
- **Settling PRs.** After the owner merged one PR and closed the other,
  `factory status` marked the jobs `done` and `closed` and removed their
  checkouts and the factory's refs in the owner's repo. The job files were
  kept.

## Bob facts confirmed

- `--command-security` lets the builder run `git add`, `git commit`,
  `gofmt`, `go vet`, `go test` and `go doc`. Whether it allows the
  `git fetch` from the verify directory that a conflict needs was not
  reached.
- `--resume` with the task id from the stream continues the same task from a
  separate process.
- Cost is read from the result event; job totals add up across rounds.
- The reviewers used only `read_file`. They did not try to edit or run
  anything, so their tool limits were not tested, only not contradicted.

## To tune

- **Committing.** The build prompt should make the final commit harder to
  forget; job 4 lost a round to it.
- **Spec questions.** Bob's open questions are good, but answers can
  contradict the rest of the spec. A check at `approve` that every answer
  agrees with "Out of scope" is out of reach, but the spec prompt could ask
  Bob to restate the rules in the criteria after the answers are in.
- **Re-approving.** An approved job whose spec is edited cannot be approved
  again until a `run` has moved it back to `spec-ready`.
- **Limits.** No step came near its turn limit. The most expensive job cost
  1.84 Bobcoins, which the old factory limited; token and cost limits are gone
  now, and the turn, time and round defaults can stay until bigger jobs show
  otherwise.

## Verdict

The owner merged the PR of job 1.
