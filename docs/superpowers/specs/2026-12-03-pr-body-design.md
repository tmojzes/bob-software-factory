# A PR description a team can read

## Why

The factory opens PRs on other teams' repos, and those teams read the PR cold:
they do not know the factory, and the PR body is the only artifact they ever
see — the job folder it points to is the owner's. Today's body is a machine
dump: the spec as raw markdown in a fence, a checks table with times, empty
sections that say "None reported.", and rounds and cost at the bottom.

## Goals

- The body leads with what the PR does, in the owner's words.
- A section that has nothing to say is not printed.
- Checks and reviews each compress to one line; their bulk sits in collapsed
  details, one detail block per check or reviewer.
- Rounds and cost are gone.
- Cut notes no longer point at a job folder the reader cannot see.

Non-goals: the PR title; the stuck and rework views; trusting Bob's words as
markdown — everything Bob or a command wrote stays defused, the Goal included,
so it renders as plain text.

## Approaches

1. **Human first, nothing lost (chosen).** Same evidence, reshaped for a cold
   reader; the bulk collapses instead of being deleted, because the team has
   no other place to read it.
2. Slim evidence card. Rejected: it deletes the spec, the check outputs and
   the reviewers' reasoning from the only place the team can see them.
3. Per-repo body templates. Rejected: overkill for one audience.

## Design

- `forge.Evidence` gains `Goal` and loses `Rounds` and `Cost`. The engine
  passes the parsed spec's `Goal` (it already parses the spec before
  publishing) and stops passing rounds and cost.
- Section order: the Goal as a two-sentence intro, as plain defused text —
  then Unproven behaviour, only when the list is non-empty — then Protected
  files changed, only when there is one, still saying to read that diff
  first — then one line for the checks — then one line for the reviews — then
  the full spec in a collapsed details block at the bottom, still fenced.
- The checks line says all passed and how many, with each check's output in a
  collapsed details whose summary names the command; the times and the table
  go. A check that did not pass is listed by name and result instead — that
  cannot happen in a published PR today, but the body says what is true
  rather than assuming the invariant.
- The reviews line is each reviewer's name and verdict, joined; each
  reviewer's full message sits in its own collapsed details.
- Cut and omit notes lose the clause about the job folder (my call: the
  reader cannot see it; the owner knows where it is). What is cut still says
  so.
- The fitting machinery is unchanged in kind: output tails are cut first,
  then the spec, then the protected diff; verdicts shrink to their first
  line; the lists say how many items they leave out.

## Left to the builder

The exact wording of the lines, and the tests: body_test.go's section tests,
and the publish and e2e tests that assert on the body.
