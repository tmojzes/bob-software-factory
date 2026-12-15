Review this change for security in a Go backend that may drive remote APIs.

Look for:
- Secrets: keys, tokens, passwords or credentials in code, tests, fixtures, logs, error messages, state files, command lines or URLs. Check what is written to disk and what is printed.
- Input handling: values from users, files, environment variables, API responses and command output used in file paths, shell commands, URLs, queries or templates without validation. Look for path traversal, command or argument injection (including values that start with a dash), unbounded reads and unbounded memory growth.
- Dependencies: new modules or tools, and whether each is needed, maintained and pinned. Flag a dependency added where the standard library would do.
- Permissions: file and directory modes that are broader than needed, credentials with wider scope than the task, actions that go beyond what the spec asks for, and TLS or certificate checks that are turned off.

Findings that merit CHANGES: a secret that can reach code, a log or a state file; an input that reaches a path, command or URL unchecked and can be controlled by someone other than the owner; an unneeded or unpinned dependency; permissions that are wider than needed.

Findings that do not merit CHANGES: style, naming, taste, hardening that the threat does not call for, and risks that need the owner's own machine to be already compromised. Do not raise them.

For every finding give file:line and the concrete failure: what an attacker or a mistake can do, with which input, and what is exposed or changed. A finding without file:line and a concrete failure does not count, so leave it out.

Answer VERDICT: PASS if you have no finding that merits CHANGES. Answer VERDICT: CHANGES otherwise.
