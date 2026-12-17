// Package progress decides whether a pass of a job made progress over the
// best so far, and whether the job has stalled. It is pure: it only compares
// open work.
package progress

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/tmojzes/bob-software-factory/internal/job"
)

// A duration is one number and unit pair, such as 1.23s, 45 ms or 3h. Jest
// puts a space before the unit ("12 ms", "1.234 s").
const duration = `\d+(?:\.\d+)?(?: ?)(?:ns|µs|us|ms|s|m|h)`

// pathBody is the rest of a path. It stops at a colon, so a trailing
// ":line:col" stays.
const pathBody = `[^\s"'` + "`" + `:)]*`

// leftEdge is what a temp path may follow: the start of a line, whitespace, a
// quote, "(", "=" or ":". It must not follow a word character or a slash, or
// "internal/tmp/foo.go" would read as a temp path.
const leftEdge = `(?m)(^|[\s"'` + "`" + `(=:])`

var (
	ansi = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	// A server on a random local port.
	ports = regexp.MustCompile(`(127\.0\.0\.1|0\.0\.0\.0|localhost|\[::1\]):\d{2,5}\b`)
	// Timestamps: RFC 3339, Go log ("2006/01/02 15:04:05"), syslog
	// ("Jan  2 15:04:05") and a bare time of day.
	timestamps = regexp.MustCompile(
		`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?` +
			`|\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)?` +
			`|\b(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) +\d{1,2} \d{2}:\d{2}:\d{2}` +
			`|\b\d{2}:\d{2}:\d{2}(?:\.\d+)?\b`)
	// Random seeds: seed=1, --randomly-seed=1, -test.shuffle 1.
	seeds = regexp.MustCompile(`(seed=|-test\.shuffle[ =])\d+`)
	// Durations: 1.23s, 45ms, (0.12s), in 3.4s, jest's (12 ms). Also the
	// "(cached)" that go test prints in place of a timing.
	//
	// Known limit: a value that carries a unit, such as "expected 100ms", is
	// taken for a duration and removed too.
	durations = regexp.MustCompile(
		`(?:\bin )?\(?\b(?:` + duration + `)+\b\)?|\(cached\)`)
	hexAddrs = regexp.MustCompile(`\b0x[0-9a-fA-F]+\b`)
	// The temp paths that do not depend on os.TempDir. The /private prefix is
	// optional, as macOS shows both /var/folders and /private/var/folders.
	tmpPaths = regexp.MustCompile(
		leftEdge + `((?:/private)?/var/folders/` + pathBody + `|/tmp/` + pathBody + `)`)
	spaces = regexp.MustCompile(`\s+`)

	tmpDirMu sync.Mutex
	tmpDir   string
	tmpDirRe *regexp.Regexp
)

// tmpDirPattern is the pattern for paths under os.TempDir(). It is made again
// only when the directory changes, as TMPDIR can.
func tmpDirPattern() *regexp.Regexp {
	dir := strings.TrimRight(os.TempDir(), "/")
	tmpDirMu.Lock()
	defer tmpDirMu.Unlock()
	if dir != tmpDir {
		tmpDir, tmpDirRe = dir, nil
		if dir != "" {
			rest := strings.TrimPrefix(dir, "/private")
			tmpDirRe = regexp.MustCompile(leftEdge + `((?:/private)?` +
				regexp.QuoteMeta(rest) + `(?:/` + pathBody + `)?)`)
		}
	}
	return tmpDirRe
}

// Normalize drops what changes between identical runs: colour codes,
// random ports, timestamps, seeds, durations, temp paths, hex addresses and go
// test timings. It then collapses runs of whitespace, so the same failure
// reads the same every time.
func Normalize(output string) string {
	output = ansi.ReplaceAllString(output, "")
	output = ports.ReplaceAllString(output, "${1}:<port>")
	if re := tmpDirPattern(); re != nil {
		output = re.ReplaceAllString(output, "${1}<tmp>")
	}
	output = tmpPaths.ReplaceAllString(output, "${1}<tmp>")
	output = timestamps.ReplaceAllString(output, " ")
	output = seeds.ReplaceAllString(output, "${1}<seed>")
	output = durations.ReplaceAllString(output, " ")
	output = hexAddrs.ReplaceAllString(output, " ")
	return strings.TrimSpace(spaces.ReplaceAllString(output, " "))
}

// Hash is the sha256, in hex, of the normalized output.
func Hash(output string) string {
	sum := sha256.Sum256([]byte(Normalize(output)))
	return hex.EncodeToString(sum[:])
}

// Progressed says whether cur made progress over prev. Some part of the open
// work must have gone down and no other part gone up. The parts are the red
// set (down when it lost gates and gained none), the failure counts, and the
// findings. A mixed pass is no progress.
//
// Code has the last word: if the red set and every hash are the same and the
// findings did not go down, there is no progress, whatever the failure counts
// say.
func Progressed(prev, cur job.OpenWork) bool {
	redDown, redUp := compareSets(prev.Red, cur.Red)
	failDown, failUp := compareFailures(prev.Failures, cur.Failures)
	findDown, findUp := cur.Findings < prev.Findings, cur.Findings > prev.Findings

	if !redDown && !redUp && hashesSame(prev, cur) && !findDown {
		return false
	}
	if redUp {
		return false
	}
	if failUp || findUp {
		return false
	}
	return redDown || failDown || findDown
}

// compareSets says whether cur lost members of prev and whether it has members
// that prev lacked. A swap is both lost and gained, so it counts as up.
func compareSets(prev, cur []string) (down, up bool) {
	in := make(map[string]bool, len(prev))
	for _, g := range prev {
		in[g] = true
	}
	now := make(map[string]bool, len(cur))
	for _, g := range cur {
		now[g] = true
		if !in[g] {
			up = true
		}
	}
	for g := range in {
		if !now[g] {
			down = true
		}
	}
	return down && !up, up
}

// compareFailures compares the failure counts per gate. A gate counted in
// prev and not in cur is green now, which counts as zero. A gate counted in
// cur and not in prev is not compared: it is newly red, which the red set
// tells, or its count was not known, as when the gates did not run.
func compareFailures(prev, cur map[string]int) (down, up bool) {
	for g, p := range prev {
		switch c := cur[g]; {
		case c < p:
			down = true
		case c > p:
			up = true
		}
	}
	return down, up
}

// hashesSame says whether every red gate's output hash is the same in both.
func hashesSame(prev, cur job.OpenWork) bool {
	for _, g := range cur.Red {
		if cur.Hashes[g] != prev.Hashes[g] {
			return false
		}
	}
	return true
}

// Stalled says whether the last n passes in a row made no progress. history
// is the open work after each pass since the owner last sent the job on. A
// pass makes progress only if it beats the best open work so far, as
// Progressed judges it, and then it is the new best. The first entry is the
// first best, so history needs n+1 entries. A job whose open work goes back
// and forth does not progress, even if every other pass beats the one before.
func Stalled(history []job.OpenWork, n int) bool {
	if n <= 0 || len(history) < n+1 {
		return false
	}
	best, without := history[0], 0
	for _, cur := range history[1:] {
		if Progressed(best, cur) {
			best, without = cur, 0
		} else {
			without++
		}
	}
	return without >= n
}
