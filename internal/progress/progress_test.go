package progress

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/job"
)

func TestNormalize(t *testing.T) {
	tmp := os.TempDir()
	runA := "2026-12-16T10:11:12Z start\n" +
		"2026/12/16 10:11:12.123456 log line\n" +
		"--- FAIL: TestLogin (0.12s)\n" +
		"    login_test.go:42: got 0xc000123456, want nil\n" +
		"    opened " + filepath.Join(tmp, "TestLogin123", "001", "db") + " in 3.4s\n" +
		"    also /tmp/work-1/x and /private/var/folders/ab/cd/T/y\n" +
		"FAIL\tpkg/auth\t1.234s\n" +
		"took 45ms\n"
	runB := "2026-12-17T23:59:01+02:00 start\n" +
		"2026/12/17 23:59:01.999 log line\n" +
		"--- FAIL: TestLogin (9.87s)\n" +
		"    login_test.go:42: got 0xc0ffee9999, want nil\n" +
		"    opened " + filepath.Join(tmp, "TestLogin999", "002", "db") + " in 11.2s\n" +
		"    also /tmp/other-9/x and /private/var/folders/zz/yy/T/y\n" +
		"FAIL\tpkg/auth\t0.002s\n" +
		"took 1ms\n"

	tests := []struct {
		name string
		a, b string
		same bool
	}{
		{"timings, temp paths, timestamps and addresses", runA, runB, true},
		{"go test ok line timing", "ok  \tpkg/a\t1.234s\n", "ok  \tpkg/a\t0.5s\n", true},
		{"cached ok line", "ok  \tpkg/a\t(cached)\n", "ok  \tpkg/a\t0.5s\n", true},
		{"whitespace runs", "a   b\n\n\tc", "a b c", true},
		{"jest timings",
			"  ✓ logs in (12 ms)\n  ✕ logs out (3 ms)\nTime:        1.234 s\n",
			"  ✓ logs in (87 ms)\n  ✕ logs out (140 ms)\nTime:        0.9 s\n", true},
		{"jest failure still differs", "✕ logs in (12 ms)\n", "✕ logs out (12 ms)\n", false},
		{"go build temp paths with line and column",
			"/tmp/go-build123/x.go:3:1: e\n", "/tmp/go-build456/x.go:3:1: e\n", true},
		{"different line in a temp file",
			"/tmp/go-build123/x.go:3:1: e\n", "/tmp/go-build123/x.go:4:1: e\n", false},
		{"a tmp directory in the repo, different files",
			"internal/tmp/foo.go:12:3: x\n", "internal/tmp/bar.go:7:1: x\n", false},
		{"a tmp directory in an absolute repo path",
			"/Users/me/proj/tmp/a.go:10:5: x\n", "/Users/me/proj/tmp/b.go:10:5: x\n", false},
		{"temp path after quote, paren and equals",
			"open \"/tmp/a1/f\" (/tmp/b1/g) dir=/tmp/c1/h\n", "open \"/tmp/a2/f\" (/tmp/b2/g) dir=/tmp/c2/h\n", true},
		{"macOS temp path with and without /private",
			"cd /private/var/folders/ab/cd/T/x\n", "cd /var/folders/zz/yy/T/x\n", true},
		{"ANSI colour codes", "\x1b[31mFAIL\x1b[0m pkg\n", "FAIL pkg\n", true},
		{"random ports",
			"listen 127.0.0.1:41234 localhost:51999 [::1]:40001\n", "listen 127.0.0.1:35000 localhost:50001 [::1]:49999\n", true},
		{"seeds",
			"seed=123 -test.shuffle 1765432100\nUsing --randomly-seed=987\n",
			"seed=456 -test.shuffle 1765999999\nUsing --randomly-seed=111\n", true},
		{"changed failing test name", "--- FAIL: TestLogin (0.1s)\n", "--- FAIL: TestLogout (0.1s)\n", false},
		{"changed message", "want 5\n", "want 6\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			na, nb := Normalize(tt.a), Normalize(tt.b)
			if (na == nb) != tt.same {
				t.Errorf("same = %v, want %v\n a: %q\n b: %q", na == nb, tt.same, na, nb)
			}
			if (Hash(tt.a) == Hash(tt.b)) != tt.same {
				t.Errorf("Hash equality not %v", tt.same)
			}
		})
	}
}

func TestHash(t *testing.T) {
	h := Hash("abc")
	if len(h) != 64 {
		t.Fatalf("hash %q is not sha256 hex", h)
	}
	if h != Hash("abc") || h == Hash("abd") {
		t.Fatal("hash is not stable or does not tell inputs apart")
	}
}

func work(red []string, hashes map[string]string, failures map[string]int, findings int) job.OpenWork {
	return job.OpenWork{Red: red, Hashes: hashes, Failures: failures, Findings: findings}
}

func TestProgressed(t *testing.T) {
	hs := func(kv ...string) map[string]string {
		m := map[string]string{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	fs := func(kv ...any) map[string]int {
		m := map[string]int{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1].(int)
		}
		return m
	}
	tests := []struct {
		name      string
		prev, cur job.OpenWork
		want      bool
	}{
		{"a gate turns green",
			work([]string{"a", "b"}, hs("a", "h1", "b", "h2"), fs("a", 1, "b", 1), 0),
			work([]string{"a"}, hs("a", "h1"), fs("a", 1), 0), true},
		{"a gate turns green but findings go up",
			work([]string{"a", "b"}, hs("a", "h1", "b", "h2"), nil, 0),
			work([]string{"a"}, hs("a", "h1"), nil, 1), false},
		{"a gate turns green but a failure count goes up",
			work([]string{"a", "b"}, hs("a", "h1", "b", "h2"), fs("a", 1), 0),
			work([]string{"a"}, hs("a", "h1"), fs("a", 2), 0), false},
		{"a new gate turns red while another turns green",
			work([]string{"a"}, hs("a", "h1"), nil, 0),
			work([]string{"b"}, hs("b", "h2"), nil, 0), false},
		{"a new gate turns red",
			work([]string{"a"}, hs("a", "h1"), nil, 0),
			work([]string{"a", "b"}, hs("a", "h1", "b", "h2"), nil, 0), false},
		{"red set order does not matter",
			work([]string{"a", "b"}, hs("a", "h1", "b", "h2"), fs("a", 3), 0),
			work([]string{"b", "a"}, hs("a", "h9", "b", "h2"), fs("a", 2), 0), true},
		{"failures 5 to 3, same set, output changed",
			work([]string{"a"}, hs("a", "h1"), fs("a", 5), 0),
			work([]string{"a"}, hs("a", "h2"), fs("a", 3), 0), true},
		{"failures 5 to 3, same set and hashes (override)",
			work([]string{"a"}, hs("a", "h1"), fs("a", 5), 0),
			work([]string{"a"}, hs("a", "h1"), fs("a", 3), 0), false},
		{"failures down in one gate, up in another",
			work([]string{"a", "b"}, hs("a", "h1", "b", "h2"), fs("a", 5, "b", 1), 0),
			work([]string{"a", "b"}, hs("a", "h3", "b", "h4"), fs("a", 3, "b", 2), 0), false},
		{"failures down, findings up",
			work([]string{"a"}, hs("a", "h1"), fs("a", 5), 1),
			work([]string{"a"}, hs("a", "h2"), fs("a", 3), 2), false},
		{"failures down, findings down",
			work([]string{"a"}, hs("a", "h1"), fs("a", 5), 2),
			work([]string{"a"}, hs("a", "h2"), fs("a", 3), 1), true},
		{"failures up, findings down",
			work([]string{"a"}, hs("a", "h1"), fs("a", 3), 2),
			work([]string{"a"}, hs("a", "h2"), fs("a", 5), 1), false},
		{"findings 4 to 2, all else the same",
			work([]string{"a"}, hs("a", "h1"), fs("a", 1), 4),
			work([]string{"a"}, hs("a", "h1"), fs("a", 1), 2), true},
		{"findings 4 to 2, all green",
			work(nil, nil, nil, 4), work(nil, nil, nil, 2), true},
		{"findings 2 to 3",
			work([]string{"a"}, hs("a", "h1"), fs("a", 1), 2),
			work([]string{"a"}, hs("a", "h1"), fs("a", 1), 3), false},
		{"failures down and findings down, same hashes",
			work([]string{"a"}, hs("a", "h1"), fs("a", 5), 4),
			work([]string{"a"}, hs("a", "h1"), fs("a", 3), 2), true},
		{"nothing changed",
			work([]string{"a"}, hs("a", "h1"), fs("a", 1), 2),
			work([]string{"a"}, hs("a", "h1"), fs("a", 1), 2), false},
		{"all empty", job.OpenWork{}, job.OpenWork{}, false},
		// The gates did not run before, so the gates that must pass were
		// taken as red, with no count: a count now is not more than none.
		{"first counts after gates that did not run",
			work([]string{"a", "b"}, hs("a", "h0", "b", "h0"), nil, 0),
			work([]string{"a"}, hs("a", "h1"), fs("a", 5), 0), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Progressed(tt.prev, tt.cur); got != tt.want {
				t.Errorf("Progressed = %v, want %v", got, tt.want)
			}
		})
	}
}

// The cheat that the integrity check finds, and its undoing: the reviewers
// find 3, a cheat leaves 1 integrity finding and no review, and undoing it
// brings the 3 back. Each pass beats the one before it every other time, but
// never the best.
func TestOscillationStalls(t *testing.T) {
	reviewed, cheated := job.OpenWork{Findings: 3}, job.OpenWork{Findings: 1}
	history := []job.OpenWork{reviewed}
	for pass := 1; pass <= 6; pass++ {
		if Stalled(history, 3) {
			if pass < 5 {
				t.Fatalf("stalled after %d passes: %+v", pass, history)
			}
			return
		}
		if pass%2 == 1 {
			history = append(history, cheated)
		} else {
			history = append(history, reviewed)
		}
	}
	t.Fatalf("never stalled: %+v", history)
}

// The first open work, of a pass whose gates did not run, has no counts. The
// passes after it count their failures, and must still beat it.
func TestImprovingAfterGatesThatDidNotRunNeverStalls(t *testing.T) {
	notRun := job.OpenWork{Red: []string{"a", "b"}, Hashes: map[string]string{"a": "h0", "b": "h0"}}
	history := []job.OpenWork{notRun}
	for n := 5; n >= 1; n-- {
		history = append(history, job.OpenWork{Red: []string{"a"}, Hashes: map[string]string{"a": "h" + string(rune('0'+n))}, Failures: map[string]int{"a": n}})
		if Stalled(history, 3) {
			t.Fatalf("stalled while the failures went down: %+v", history)
		}
	}
}

func TestStalled(t *testing.T) {
	// w(k) is a distinct state per k, so a step is progress only when k falls.
	w := func(k int) job.OpenWork { return job.OpenWork{Findings: k} }
	tests := []struct {
		name    string
		history []job.OpenWork
		n       int
		want    bool
	}{
		{"3 passes without progress", []job.OpenWork{w(5), w(5), w(5), w(6)}, 3, true},
		{"2 passes without progress", []job.OpenWork{w(5), w(4), w(4), w(4)}, 3, false},
		{"a pass that progressed resets the count", []job.OpenWork{w(5), w(5), w(4), w(5), w(5)}, 3, false},
		{"progress before the last n does not matter", []job.OpenWork{w(9), w(5), w(5), w(5), w(5)}, 3, true},
		{"history shorter than n+1", []job.OpenWork{w(5), w(5), w(5)}, 3, false},
		{"empty history", nil, 3, false},
		{"n of 1", []job.OpenWork{w(5), w(5)}, 1, true},
		{"n of 0 never stalls", []job.OpenWork{w(5), w(5)}, 0, false},
		// Judged against the best so far, not the pass before.
		{"A, B, A, B stalls", []job.OpenWork{w(3), w(1), w(3), w(1), w(3)}, 3, true},
		{"A, B, A, B, before stall-passes", []job.OpenWork{w(3), w(1), w(3), w(1)}, 3, false},
		{"steady progress never stalls", []job.OpenWork{w(9), w(8), w(7), w(6), w(5), w(4), w(3)}, 1, false},
		{"a regression, then a pass that beats the best", []job.OpenWork{w(5), w(4), w(6), w(5), w(3)}, 3, false},
		{"a regression, then a pass that only beats the regression", []job.OpenWork{w(5), w(4), w(6), w(5), w(4)}, 3, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Stalled(tt.history, tt.n); got != tt.want {
				t.Errorf("Stalled = %v, want %v", got, tt.want)
			}
		})
	}
}
