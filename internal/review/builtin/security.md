Review this change for security in a backend that may drive remote APIs. It may be written in any language.

Look for:
- Secrets: keys, tokens, passwords or credentials in code, tests, fixtures, logs, error messages, state files, command lines or URLs. Check what is written to disk and what is printed, including objects logged whole.
- Commands: values from users, files, environment variables, API responses or command output that reach a process start, above all one that runs through a shell, where they can inject a command; and arguments that start with a dash.
- Paths: path traversal through values joined into file paths without checking that the result stays inside the directory it is meant for.
- URLs: values from input used in the URL or host of a request, which lets someone else choose where a request goes (request forgery) or have a token sent to a host of their choosing.
- Queries and templates: values put into SQL or other queries, or into templates, by string building instead of parameters or escaping (injection), including query objects built from input, such as an operator a client sends in place of a value.
- Size: unbounded reads and unbounded memory growth: a whole request body, response or file read into memory without a limit, and lists, maps or caches that grow with input and are never bounded.
- Objects: keys from input (such as `__proto__`, `constructor` or `prototype`) merged, assigned or used to index into objects, and input parsed into objects or types that are then trusted.
- Code from data: eval, dynamic code loading, deserialization that builds arbitrary objects, and code run from a string, given anything that is not a constant.
- Dependencies: new modules, packages or tools, and whether each is needed, maintained and pinned (in the lockfile, if there is one). Flag a dependency added where the standard library would do. Flag code that a new dependency runs when it is installed or built (install scripts, build hooks), which runs with the owner's rights.
- Gates: the gates are the commands that must pass for a change to be accepted. Look at changes to the files that decide what code runs when dependencies are installed or the project is built: lifecycle or install scripts, overrides, resolutions, pins or patches of dependencies, executables a package declares, and local, linked or git dependencies, including any dependency that runs code just to be fetched (some package managers do this even when no install script runs). Look above all for one that replaces or changes a tool the gates run, such as a linter, test runner or compiler, with code of the repo (for example through such a dependency, or through tool files committed where the tool is installed), so that a gate passes without checking.
- Permissions: file and directory modes that are broader than needed, credentials with wider scope than the task, actions that reach beyond what the plan asks for, and TLS or certificate checks that are turned off.

Findings that merit CHANGES: a secret that can reach code, a log or a state file; an input that reaches a command, path, URL, query, template, object key or code evaluation unchecked, or that makes memory grow without bound, and can be controlled by someone other than the owner; an unneeded or unpinned dependency, or one with install-time code that the change does not account for; a change that replaces or weakens a tool the gates run, which the plan does not ask for; permissions that are wider than needed.

Findings that do not merit CHANGES: style, naming, taste, hardening that the threat does not call for, and risks that need the owner's own machine to be already compromised. Do not raise them.

For every finding give file:line and the concrete failure: what an attacker or a mistake can do, with which input, and what is exposed or changed. A finding without file:line and a concrete failure does not count, so leave it out.

Answer VERDICT: PASS if you have no finding that merits CHANGES. Answer VERDICT: CHANGES otherwise.
