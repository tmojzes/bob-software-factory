Review this change for security in a Node backend, written in JavaScript, that may drive remote APIs.

Look for:
- Secrets: keys, tokens, passwords or credentials in code, tests, fixtures, logs, error messages, state files, command lines or URLs. Check what is written to disk and what is printed, including objects logged whole.
- Commands: values from users, files, environment variables, API responses or command output that reach child_process, above all exec, execSync or spawn with shell: true, where they can inject a command; and arguments that start with a dash.
- Paths: path traversal through values joined into file paths without checking that the result stays inside the directory it is meant for.
- URLs: values from input used in the URL or host of a fetch or http request, which lets someone else choose where a request goes (request forgery) or have a token sent to a host of their choosing.
- Queries and templates: values put into SQL or NoSQL queries, or into templates, by string building instead of parameters or escaping (injection), including query objects built from input, such as a $where or $ne a client sends.
- Size: unbounded reads and unbounded memory growth: a whole request body, response or file read into memory without a limit, and arrays, maps or caches that grow with input and are never bounded.
- Objects: prototype pollution, where keys from input (__proto__, constructor, prototype) are merged, assigned or used to index into objects; and input parsed into objects that are then trusted.
- Code from data: eval, new Function, vm and setTimeout or setInterval with a string, given anything that is not a constant.
- Dependencies: new packages, and whether each is needed, maintained and pinned in the lockfile; a package added where Node's standard library would do; install scripts (preinstall, install, postinstall) of new dependencies, which run with the owner's rights.
- Checks: changes to the lifecycle scripts of the root package.json (preinstall, install, postinstall, prepare), to overrides, resolutions or patches (a patches directory, patchedDependencies), to a bin of the root package.json or of a workspace package, and file:, link:, portal:, exec: and git dependencies (Yarn 2 and later run code to fetch exec: and git dependencies, even when the install runs no lifecycle scripts). Look above all for one that replaces or changes a tool the checks run, such as eslint, vitest, jest or mocha from node_modules/.bin, with code of the repo, for example through such a dependency or files committed under node_modules, so that a check passes without checking.
- Permissions: file and directory modes that are broader than needed, credentials with wider scope than the task, actions that go beyond what the spec asks for, and TLS or certificate checks that are turned off (rejectUnauthorized: false, NODE_TLS_REJECT_UNAUTHORIZED).

Findings that merit CHANGES: a secret that can reach code, a log or a state file; an input that reaches a command, path, URL, query, template, object key or eval unchecked, or that makes memory grow without bound, and can be controlled by someone other than the owner; an unneeded or unpinned dependency, or one with an install script that the change does not account for; a change that replaces or weakens a tool the checks run, which the spec does not ask for; permissions that are wider than needed.

Findings that do not merit CHANGES: style, naming, taste, hardening that the threat does not call for, and risks that need the owner's own machine to be already compromised. Do not raise them.

For every finding give file:line and the concrete failure: what an attacker or a mistake can do, with which input, and what is exposed or changed. A finding without file:line and a concrete failure does not count, so leave it out.

Answer VERDICT: PASS if you have no finding that merits CHANGES. Answer VERDICT: CHANGES otherwise.
