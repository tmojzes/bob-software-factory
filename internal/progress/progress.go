// Package progress decides whether a pass of a job made progress, and
// whether the job has stalled. It is pure: it only compares open work.
package progress

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"regexp"
	"strings"

	"github.com/tmojzes/bob-software-factory/internal/job"
)

// A duration is one or more number and unit pairs, such as 1.23s or 1h2m3s.
const duration = `\d+(?:\.\d+)?(?:ns|µs|us|ms|s|m|h)`

var (
	// Timestamps: RFC 3339, Go log ("2006/01/02 15:04:05"), syslog
	// ("Jan  2 15:04:05") and a bare time of day.
	timestamps = regexp.MustCompile(
		`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?` +
			`|\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)?` +
			`|\b(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) +\d{1,2} \d{2}:\d{2}:\d{2}` +
			`|\b\d{2}:\d{2}:\d{2}(?:\.\d+)?\b`)
	// Durations: 1.23s, 45ms, (0.12s), in 3.4s. Also the "(cached)" that go
	// test prints in place of a timing.
	durations = regexp.MustCompile(
		`(?:\bin )?\(?\b(?:` + duration + `)+\b\)?|\(cached\)`)
	hexAddrs = regexp.MustCompile(`\b0x[0-9a-fA-F]+\b`)
	tmpPaths = regexp.MustCompile(`(?:/private)?/var/folders/[^\s"'` + "`" + `]*|/tmp/[^\s"'` + "`" + `]*`)
	spaces   = regexp.MustCompile(`\s+`)
)

// Normalize drops what changes between identical runs: timestamps, durations,
// temp paths, hex addresses and go test timings. It then collapses runs of
// whitespace, so the same failure reads the same every time.
func Normalize(output string) string {
	// The system temp directory differs between machines and runs.
	if dir := strings.TrimRight(os.TempDir(), "/"); dir != "" {
		output = regexp.MustCompile(regexp.QuoteMeta(dir)+`(?:/[^\s"'`+"`"+`]*)?`).
			ReplaceAllString(output, "<tmp>")
	}
	output = tmpPaths.ReplaceAllString(output, "<tmp>")
	output = timestamps.ReplaceAllString(output, " ")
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

// compareFailures compares the failure counts per gate. A gate that is not in
// a map counts as zero.
func compareFailures(prev, cur map[string]int) (down, up bool) {
	for g, p := range prev {
		switch c := cur[g]; {
		case c < p:
			down = true
		case c > p:
			up = true
		}
	}
	for g, c := range cur {
		if _, ok := prev[g]; !ok && c > 0 {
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

// Stalled says whether the last n passes in a row made no progress. It needs
// n+1 entries in history, as a pass is judged against the one before it.
func Stalled(history []job.OpenWork, n int) bool {
	if n <= 0 || len(history) < n+1 {
		return false
	}
	for i := len(history) - n; i < len(history); i++ {
		if Progressed(history[i-1], history[i]) {
			return false
		}
	}
	return true
}
