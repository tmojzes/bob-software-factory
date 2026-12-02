// Package review loads the reviewers a job uses and reads their verdicts.
// Nobody watches a reviewer, so a verdict is never guessed: anything but the
// two exact words is an error.
package review

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
)

//go:embed builtin/*/*.md
var builtin embed.FS

// Reviewer is a name and the instructions its prompt starts with.
type Reviewer struct {
	Name, Instructions string
}

// Verdict is what a reviewer decided.
type Verdict string

const (
	Pass    Verdict = "PASS"
	Changes Verdict = "CHANGES"
)

// validName is the same rule the config applies. It is checked again because
// the name becomes part of a path.
var validName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// Files gives the content of a reviewer's file, and where it is, for errors.
// The error wraps gitx.ErrNoFile if there is no such file.
type Files func(ctx context.Context, name string) (content []byte, where string, err error)

// AtCommit is the files .factory/reviewers/<name>.md in commit, which is one
// of the base branch.
func AtCommit(o gitx.Owner, commit string) Files {
	return func(ctx context.Context, name string) ([]byte, string, error) {
		file := ".factory/reviewers/" + name + ".md"
		content, err := o.ShowAt(ctx, commit, file)
		return content, file + " at " + commit, err
	}
}

// InDir is the files <name>.md in dir, which is the owner's.
func InDir(dir string) Files {
	return func(ctx context.Context, name string) ([]byte, string, error) {
		path := filepath.Join(dir, name+".md")
		if err := ctx.Err(); err != nil {
			return nil, path, err
		}
		content, found, err := config.ReadFile(path)
		if err == nil && !found {
			err = fmt.Errorf("%s: %w", path, gitx.ErrNoFile)
		}
		return content, path, err
	}
}

// Load returns the named reviewers in order. A file of that name in files
// replaces the built-in of that name for the language. A name that is neither
// is an error, as is an empty file.
func Load(ctx context.Context, files Files, language string, names []string) ([]Reviewer, error) {
	// It becomes part of a path too.
	if language != config.Go && language != config.JavaScript {
		return nil, fmt.Errorf("there are no built-in reviewers for the language %q", language)
	}
	if len(names) == 0 {
		return nil, errors.New("no reviewers named")
	}
	seen := make(map[string]bool)
	var out []Reviewer
	for _, name := range names {
		if !validName.MatchString(name) {
			return nil, fmt.Errorf("reviewer name %q must match %s", name, validName)
		}
		if seen[name] {
			return nil, fmt.Errorf("reviewer %q is listed twice", name)
		}
		seen[name] = true

		content, where, err := files(ctx, name)
		switch {
		case err == nil:
			if strings.TrimSpace(string(content)) == "" {
				return nil, fmt.Errorf("%s is empty", where)
			}
			out = append(out, Reviewer{Name: name, Instructions: string(content)})
		case errors.Is(err, gitx.ErrNoFile):
			text, err := builtin.ReadFile("builtin/" + language + "/" + name + ".md")
			if err != nil {
				return nil, fmt.Errorf("no reviewer %q: there is no built-in of that name and no %s", name, where)
			}
			out = append(out, Reviewer{Name: name, Instructions: string(text)})
		default:
			return nil, fmt.Errorf("reviewer %q: %w", name, err)
		}
	}
	return out, nil
}

// quoteLimit is the most of a bad message that an error repeats.
const quoteLimit = 200

// ParseVerdict reads the verdict from a reviewer's final message. The first
// line that is not blank must be exactly "VERDICT: PASS" or "VERDICT: CHANGES".
// Trailing spaces and a carriage return are tolerated. Nothing else is.
func ParseVerdict(message string) (Verdict, error) {
	first := ""
	for _, line := range strings.Split(message, "\n") {
		if strings.TrimSpace(line) != "" {
			first = strings.TrimRight(line, " \t\r")
			break
		}
	}
	switch first {
	case "VERDICT: PASS":
		return Pass, nil
	case "VERDICT: CHANGES":
		return Changes, nil
	}
	return "", fmt.Errorf("the message does not begin with VERDICT: PASS or VERDICT: CHANGES: %s", quote(message))
}

// quote shows at most quoteLimit characters of message.
func quote(message string) string {
	runes := []rune(message)
	more := ""
	if len(runes) > quoteLimit {
		runes, more = runes[:quoteLimit], " (cut)"
	}
	return strconv.Quote(string(runes)) + more
}

// Findings joins the reviewers' messages into one document, in name order.
func Findings(byReviewer map[string]string) string {
	names := make([]string, 0, len(byReviewer))
	for name := range byReviewer {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, name := range names {
		fmt.Fprintf(&b, "## %s\n\n%s\n\n", name, strings.TrimSpace(byReviewer[name]))
	}
	return b.String()
}
