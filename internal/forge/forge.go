// Package forge talks to GitHub, including GitHub Enterprise hosts, through
// the gh CLI: it opens a PR, keeps its description up to date, reads what
// people said about it, and builds the description from the evidence. The
// factory never merges a PR and never forces anything; this package has no
// call that could.
package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/proc"
)

// ghTimeout is how long each gh call may take.
const ghTimeout = 2 * time.Minute

// commentMarker is added to every comment the factory posts, so that Feedback
// can leave those out. It is an HTML comment, which GitHub does not show.
const commentMarker = "<!-- bob-software-factory:comment -->"

// maxTitle is GitHub's limit for a PR title.
const maxTitle = 256

// maxThreadPages bounds the paging through review threads.
const maxThreadPages = 50

// PR is a pull request to open or update.
type PR struct {
	// Dir is a checkout of the repository, where gh finds it.
	Dir string
	// Host is the host of the forge, for example git.example.com.
	Host string
	// Base is the branch the PR targets and Branch the branch it comes from.
	Base, Branch string
	Title, Body  string
}

// ErrLocal means that a call failed at what it does on this machine alone,
// such as writing the description to a file for gh. GitHub has not refused
// anything.
var ErrLocal = errors.New("failed on this machine")

// GH uses the gh CLI.
type GH struct{}

var (
	validHost = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?$`)
	// prPath is the path of a PR's URL.
	prPath = regexp.MustCompile(`^/([^/]+)/([^/]+)/pull/([0-9]+)$`)
)

// gh runs gh with the settings every call gets: no prompts, no colour, no
// update check, no input, the forge's host, and a time limit. It returns
// standard output; a failing gh is an error that carries what it said.
func gh(ctx context.Context, dir, host string, args ...string) (string, error) {
	res, err := proc.Run(ctx, proc.Cmd{
		Dir:  dir,
		Args: append([]string{"gh"}, args...),
		Env: []string{
			"GH_HOST=" + host,
			"GH_PROMPT_DISABLED=1",
			"GH_NO_UPDATE_NOTIFIER=1",
			"NO_COLOR=1",
		},
		Timeout: ghTimeout,
	})
	name := "gh " + strings.Join(args[:min(len(args), 2)], " ")
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("%s: exit status %d: %s", name, res.ExitCode, clip(oneLine(res.Stderr), 500))
	}
	return res.Stdout, nil
}

// Upsert opens a PR for p.Branch, or, if one is already open for that branch
// against p.Base, updates its title and description. It returns the URL. What
// fails on this machine, and not at GitHub, is ErrLocal.
func (GH) Upsert(ctx context.Context, p PR) (string, error) {
	if !validHost.MatchString(p.Host) {
		return "", fmt.Errorf("not a forge host: %q", p.Host)
	}
	for name, ref := range map[string]string{"branch": p.Branch, "base": p.Base} {
		if err := checkRef(ref); err != nil {
			return "", fmt.Errorf("%s %q: %w", name, ref, err)
		}
	}
	title := cleanTitle(p.Title)
	if title == "" {
		return "", errors.New("the PR has no title")
	}
	if n := size(p.Body); n > maxBody {
		return "", fmt.Errorf("the PR description has %d characters, more than the %d allowed", n, maxBody)
	}

	existing, err := openPR(ctx, p)
	if err != nil {
		return "", err
	}
	file, err := writeTemp(p.Body)
	if err != nil {
		return "", err
	}
	defer os.Remove(file)

	if existing != "" {
		_, err := gh(ctx, p.Dir, p.Host, "pr", "edit", existing, "--title", title, "--body-file", file)
		return existing, err
	}
	stdout, err := gh(ctx, p.Dir, p.Host, "pr", "create", "--title", title, "--body-file", file, "--base", p.Base, "--head", p.Branch)
	if err != nil {
		return "", err
	}
	created := lastLine(stdout)
	if _, _, _, _, err := parsePRURL(created, p.Host); err != nil {
		return "", fmt.Errorf("gh pr create printed %q: %w", created, err)
	}
	return created, nil
}

// openPR returns the URL of the open PR from p.Branch into p.Base in this
// repository, or "". Two of them are an error.
func openPR(ctx context.Context, p PR) (string, error) {
	stdout, err := gh(ctx, p.Dir, p.Host, "pr", "list", "--head", p.Branch, "--base", p.Base, "--state", "open", "--json", "url,headRefName,isCrossRepository")
	if err != nil {
		return "", err
	}
	var listed []struct {
		URL               string `json:"url"`
		HeadRefName       string `json:"headRefName"`
		IsCrossRepository bool   `json:"isCrossRepository"`
	}
	if err := json.Unmarshal([]byte(stdout), &listed); err != nil {
		return "", fmt.Errorf("gh pr list: not the JSON that was asked for: %w", err)
	}
	var urls []string
	for _, l := range listed {
		if l.HeadRefName == p.Branch && !l.IsCrossRepository {
			urls = append(urls, l.URL)
		}
	}
	switch len(urls) {
	case 0:
		return "", nil
	case 1:
		if _, _, _, _, err := parsePRURL(urls[0], p.Host); err != nil {
			return "", fmt.Errorf("gh pr list gave %q: %w", urls[0], err)
		}
		return urls[0], nil
	}
	return "", fmt.Errorf("%d open PRs from %s into %s: %s", len(urls), p.Branch, p.Base, strings.Join(urls, ", "))
}

// State returns OPEN, MERGED or CLOSED.
func (GH) State(ctx context.Context, dir, prURL string) (string, error) {
	host, _, _, _, err := parsePRURL(prURL, "")
	if err != nil {
		return "", err
	}
	stdout, err := gh(ctx, dir, host, "pr", "view", prURL, "--json", "state")
	if err != nil {
		return "", err
	}
	var v struct{ State string }
	if err := json.Unmarshal([]byte(stdout), &v); err != nil {
		return "", fmt.Errorf("gh pr view: not the JSON that was asked for: %w", err)
	}
	if !slices.Contains([]string{"OPEN", "MERGED", "CLOSED"}, v.State) {
		return "", fmt.Errorf("gh pr view: unknown state %q", v.State)
	}
	return v.State, nil
}

// Comment adds a comment to the PR. The factory's comments carry a hidden
// marker, which Feedback leaves out. In text, HTML is escaped and mentions,
// references and closing links are defused, fenced or not.
func (GH) Comment(ctx context.Context, dir, prURL, text string) error {
	host, _, _, _, err := parsePRURL(prURL, "")
	if err != nil {
		return err
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("no comment to post")
	}
	file, err := writeTemp(defuse(htmlEscape.Replace(text)) + "\n\n" + commentMarker + "\n")
	if err != nil {
		return err
	}
	defer os.Remove(file)
	_, err = gh(ctx, dir, host, "pr", "comment", prURL, "--body-file", file)
	return err
}

// Available returns nil if gh is installed and logged in to host.
func (GH) Available(ctx context.Context, host string) error {
	if !validHost.MatchString(host) {
		return fmt.Errorf("not a forge host: %q", host)
	}
	res, err := proc.Run(ctx, proc.Cmd{
		Args:    []string{"gh", "auth", "status", "--hostname", host},
		Env:     []string{"GH_HOST=" + host, "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "NO_COLOR=1"},
		Timeout: ghTimeout,
	})
	if err != nil {
		return fmt.Errorf("gh is not available: %w", err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("gh is not logged in to %s: %s", host, clip(oneLine(res.Stderr), 300))
	}
	return nil
}

// checkRef accepts a branch name that gh cannot take for something else.
func checkRef(ref string) error {
	switch {
	case ref == "":
		return errors.New("empty")
	case strings.HasPrefix(ref, "-"):
		return errors.New("starts with a dash")
	case strings.Contains(ref, ":"):
		return errors.New("contains a colon, which gh reads as an owner")
	case strings.ContainsFunc(ref, func(r rune) bool { return r <= ' ' || r == 0x7f }):
		return errors.New("contains a space or a control character")
	}
	return nil
}

// cleanTitle makes a title one line that mentions and references cannot
// act through.
func cleanTitle(title string) string {
	return clipUnits(defuse(oneLine(title)), maxTitle)
}

// parsePRURL checks that raw is the https URL of a PR and returns its host,
// owner, repository and number. With wantHost, the host must be that one.
func parsePRURL(raw, wantHost string) (host, owner, repo string, number int, err error) {
	u, err := url.Parse(raw)
	if err != nil || raw != strings.TrimSpace(raw) {
		return "", "", "", 0, fmt.Errorf("not a URL: %q", raw)
	}
	switch {
	case u.Scheme != "https":
		err = errors.New("not an https URL")
	case u.User != nil || u.RawQuery != "" || u.Fragment != "":
		err = errors.New("URL has more than a host and a path")
	case !validHost.MatchString(u.Host):
		err = fmt.Errorf("not a forge host: %q", u.Host)
	case wantHost != "" && !strings.EqualFold(u.Host, wantHost):
		err = fmt.Errorf("on host %s, not %s", u.Host, wantHost)
	}
	m := prPath.FindStringSubmatch(u.Path)
	if err == nil && m == nil {
		err = errors.New("not the URL of a pull request")
	}
	if err != nil {
		return "", "", "", 0, fmt.Errorf("%s: %w", clip(oneLine(raw), 200), err)
	}
	number, _ = strconv.Atoi(m[3])
	return strings.ToLower(u.Host), m[1], m[2], number, nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// writeTemp puts text in a new file that only the owner can read. An error is
// ErrLocal.
func writeTemp(text string) (string, error) {
	f, err := os.CreateTemp("", "factory-pr-*.md")
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrLocal, err)
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", fmt.Errorf("%w: %w", ErrLocal, err)
	}
	_, err = f.WriteString(text)
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(f.Name())
		return "", fmt.Errorf("%w: %w", ErrLocal, err)
	}
	return f.Name(), nil
}
