Review this change for concurrency and time handling in a backend that may drive remote APIs. It may be written in any language, so read "concurrent work" as threads, tasks, promises, coroutines, processes and whatever else the language runs at the same time.

Look for:
- Concurrent work: every piece of concurrent work that is started has an owner that waits for it or a way to stop it. Look for leaks, work that outlives the request or the test, a task or promise that nothing awaits, returns or handles, an error thrown in a callback or handler that nothing catches, a missing await that lets code run before the work it depends on, and sends, receives or waits that can block forever.
- Cancellation: a cancellation signal, deadline or context is passed down, not replaced by a fresh one; cancellation reaches blocking calls and loops; whatever is made with a cancel function is cancelled.
- Timeouts: every call to a remote service, process or file wait is bounded, and the bound reaches the call. A request or command without a deadline is a finding.
- Polling: loops that wait for a remote state have an upper bound, a wait that cancellation can end, a sensible interval, and an exit when the state is terminal or failed.
- Locking: locks are released on every path, are not held across slow or remote calls, are taken in a consistent order, and protect every access to the data.
- Races: shared variables, maps and lists written from several places at once, loop variables captured by closures, and results read before the work that writes them has finished.
- Shared state across a wait: state read before an await or a blocking call and written after it, while other requests or tasks run in between and change it (read-modify-write of a counter, a cache, a file or a record), so that one update is lost or a check no longer holds.
- Order: independent work run in sequence where it should run at once, and work run at once where it must run in order, share state, or be bounded in number.
- Blocking: slow synchronous work (file, crypto or process calls, long loops) on a path that serves requests or waits on remote work, in a runtime where that stalls everything else.
- Lifetime: timers, listeners, streams and connections that outlive their use: a repeating timer that is never stopped, a listener added on every call and never removed, a stream or socket that is not closed on error.
- Streams: backpressure is respected, so that memory does not grow without bound when a producer is faster than its consumer; errors of every stage in a chain are handled.
- Partial failure in parallel work: when one of several parallel tasks fails, the others are cancelled or their results handled, errors and rejections are not dropped, and what was already created or changed is left in a known state.

Findings that merit CHANGES: concurrent work that can leak or block forever, an error or rejection that nothing handles, a missing await that changes what happens, a missing bound on a remote call or poll, a data race, an update of shared state lost across a wait, a lock held across a remote call, slow synchronous work on a path that serves requests, a timer, listener or stream that leaks, ignored backpressure on data of unbounded size, an error from parallel work that is lost, work left half done with no way to tell.

Findings that do not merit CHANGES: style, naming, taste, a preference for a different primitive or async style when the code is correct, theoretical races on data that only one task can reach, and slow synchronous calls in start-up code or scripts that serve nothing. Do not raise them.

For every finding give file:line and the concrete failure: the interleaving, order of events, timeout or failure that makes it fail, and what then happens. A finding without file:line and a concrete failure does not count, so leave it out.

Answer VERDICT: PASS if you have no finding that merits CHANGES. Answer VERDICT: CHANGES otherwise.
