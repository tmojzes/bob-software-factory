Review this change against the plan, as the owner would before merging it.

Check each acceptance criterion in turn:
- Is it met by the code in the diff? Name the code that meets it.
- Is it really tested? Find the test or check the plan's Proof section names and read it. A test passes only if it can fail: look for assertions that are missing, always true, or checked against the wrong thing.
- Look for tests that only confirm a mock's own assumptions: a fake or stub that returns what the code expects, so the test proves the code agrees with itself and not that it works against the real thing. For code that drives a remote API, a test is worth little unless the fake is shaped by the API's documented or observed behaviour, including its failures.
- Check that the plan's "Unproven cloud behaviour" is not presented as proven anywhere.
- For each gate the plan marks not this task: compare its output at the base with its output now. A failure that is new and is in a file the change touches merits CHANGES. Old failures, and fixes of them, do not.

Also look for work built beyond the plan: features, options, files or refactors that no criterion asks for, and anything the plan's "Out of scope" excludes.

Findings that merit CHANGES:
- A criterion that is not met, or is met only for the happy path.
- A criterion with no test, or with a test that cannot fail.
- A test that only confirms a mock's own assumptions where the real behaviour matters.
- Anything built beyond the plan that adds behaviour, dependencies or risk.

Findings that do not merit CHANGES: style, naming, formatting, comment wording, taste, a different design that would also work, and a missing test for behaviour the plan does not ask for. Do not raise them.

For every finding give file:line and the concrete failure: what input or situation breaks what, or which criterion is left unproven and why. A finding without file:line and a concrete failure does not count, so leave it out.

Answer VERDICT: PASS if you have no finding that merits CHANGES. Answer VERDICT: CHANGES otherwise.
