# <short title for the job>

## Goal
<One or two sentences: the outcome this job delivers, in the owner's words. Must not be empty.>

## Out of scope
<What this job must not change or attempt, as prose or `- ` bullets. Write `- none` if nothing.>

## Gates
<Filled in for you with every gate and its state at the base. For each red gate, replace the choice with `must pass` or `not this task: <reason>`. Do not change green gates.>
- `<gate command>`: red at base, <must pass | not this task: reason>

## Acceptance criteria
<A numbered list. Each item is one testable statement that the change is done.>
1. <criterion>

## Proof
<One numbered line per criterion, in the same order: the command or check that shows that criterion holds.>
1. <proof>

## Steps
<The steps you intend, in order, for the builder.>
1. <step>

## Unproven cloud behaviour
<Behaviour that cannot be checked locally (for example against Bob or CI). The owner confirms each one. Write `- none` if nothing.>
- none

## Gate files
<The files the gates depend on: task runner files, linter, test and build configuration, scripts a gate runs. They become protected for this job. Same syntax as `protected` in the config. Write `- none` if nothing.>
- none

## Protected paths
<The protected repo paths this job must change, and why, one per line as `- path: reason`. A job that changes a protected path not named here is refused. A path is exact, or a directory ending in `/`. No wildcards, absolute paths, `..` or empty reasons. Write `- none` if nothing.>
- none

## Open questions
<Questions the owner must answer before approval. Each is `- Q: question`, with the answer on an indented `A:` line. An empty `A:` blocks approval. Write `- none` if nothing.>
- none
