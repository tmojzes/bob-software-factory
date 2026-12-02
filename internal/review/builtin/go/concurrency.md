Review this change for concurrency and time handling in a Go backend that may drive remote APIs.

Look for:
- Goroutine lifetime: every goroutine started has an owner that waits for it or a way to stop it. Look for leaks, goroutines that outlive the request or the test, and sends or receives that can block forever.
- Context use: a context.Context is passed down, not replaced by context.Background(); cancellation reaches blocking calls and loops; contexts made with a cancel function are cancelled.
- Timeouts: every call to a remote service, process or file wait is bounded. An HTTP client or command without a deadline is a finding.
- Polling: loops that wait for a remote state have an upper bound, a sleep that respects the context, a sensible interval, and an exit when the state is terminal or failed.
- Locking: locks are released on every path, are not held across slow or remote calls, are taken in a consistent order, and protect every access to the data.
- Races: shared variables, maps and slices written from several goroutines, loop variables captured by closures, and results read before the goroutine that writes them has finished.
- Partial failure in parallel work: when one of several parallel tasks fails, the others are cancelled or their results handled, errors are not dropped, and what was already created or changed is left in a known state.

Findings that merit CHANGES: a goroutine that can leak or block forever, a missing bound on a remote call or poll, a data race, a lock held across a remote call, an error from parallel work that is lost, work left half done with no way to tell.

Findings that do not merit CHANGES: style, naming, taste, a preference for a different primitive when the code is correct, and theoretical races on data that only one goroutine can reach. Do not raise them.

For every finding give file:line and the concrete failure: the interleaving, timeout or failure that makes it go wrong, and what then happens. A finding without file:line and a concrete failure does not count, so leave it out.

Answer VERDICT: PASS if you have no finding that merits CHANGES. Answer VERDICT: CHANGES otherwise.
