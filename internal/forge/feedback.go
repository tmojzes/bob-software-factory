package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// threadsQuery reads the review threads of a PR, a hundred at a time.
const threadsQuery = `query($owner: String!, $name: String!, $number: Int!, $cursor: String) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      reviewThreads(first: 100, after: $cursor) {
        pageInfo { hasNextPage endCursor }
        nodes {
          isResolved
          isOutdated
          path
          line
          originalLine
          comments(first: 100) {
            totalCount
            nodes { author { login } body }
          }
        }
      }
    }
  }
}`

type author struct{ Login string }

func (a *author) name() string {
	if a == nil || a.Login == "" {
		return "ghost"
	}
	return a.Login
}

type thread struct {
	IsResolved   bool
	IsOutdated   bool
	Path         string
	Line         int
	OriginalLine int
	Comments     struct {
		TotalCount int
		Nodes      []struct {
			Author *author
			Body   string
		}
	}
}

// location is path:line. An outdated thread has lost its line in the current
// diff, so it points at the line it was written on.
func (t thread) location() string {
	line := t.Line
	if t.IsOutdated && t.OriginalLine > 0 || line == 0 {
		line = t.OriginalLine
	}
	if line == 0 {
		return t.Path
	}
	return t.Path + ":" + strconv.Itoa(line)
}

// Feedback returns what people said about the PR, as Markdown for the
// builder: unresolved review threads, reviews with a body, conversation
// comments that the factory did not post, and the CI checks that failed. It
// returns "" when there is nothing. What people wrote is data and is shown in
// code fences.
func (GH) Feedback(ctx context.Context, dir, prURL string) (string, error) {
	host, owner, repo, number, err := parsePRURL(prURL, "")
	if err != nil {
		return "", err
	}
	threads, err := reviewThreads(ctx, dir, host, owner, repo, number)
	if err != nil {
		return "", err
	}
	stdout, err := gh(ctx, dir, host, "pr", "view", prURL, "--json", "reviews,comments,statusCheckRollup")
	if err != nil {
		return "", err
	}
	var view struct {
		Reviews []struct {
			Author *author
			State  string
			Body   string
		}
		Comments []struct {
			Author *author
			Body   string
		}
		StatusCheckRollup []struct {
			Name       string
			Context    string
			Conclusion string
			State      string
		}
	}
	if err := json.Unmarshal([]byte(stdout), &view); err != nil {
		return "", fmt.Errorf("gh pr view: not the JSON that was asked for: %w", err)
	}

	var sections []string
	var b strings.Builder
	for _, t := range threads {
		if t.IsResolved {
			continue
		}
		b.WriteString("### " + oneLine(t.location()))
		if t.IsOutdated {
			b.WriteString(" (outdated)")
		}
		b.WriteString("\n\n")
		for _, c := range t.Comments.Nodes {
			b.WriteString("**" + c.Author.name() + "**\n\n" + fenced(c.Body, "") + "\n")
		}
		if left := t.Comments.TotalCount - len(t.Comments.Nodes); left > 0 {
			fmt.Fprintf(&b, "_%d more comments in this thread are not shown._\n\n", left)
		}
	}
	sections = appendSection(sections, "Unresolved review threads", &b)

	for _, r := range view.Reviews {
		if strings.TrimSpace(r.Body) != "" {
			b.WriteString("### " + r.Author.name() + " (" + oneLine(r.State) + ")\n\n" + fenced(r.Body, "") + "\n")
		}
	}
	sections = appendSection(sections, "Reviews", &b)

	for _, c := range view.Comments {
		if !strings.Contains(c.Body, commentMarker) {
			b.WriteString("### " + c.Author.name() + "\n\n" + fenced(c.Body, "") + "\n")
		}
	}
	sections = appendSection(sections, "Conversation", &b)

	for _, c := range view.StatusCheckRollup {
		switch {
		case c.Name != "" && failedConclusions[c.Conclusion]:
			b.WriteString("- " + oneLine(c.Name) + " (" + strings.ToLower(c.Conclusion) + ")\n")
		case c.Name == "" && c.Context != "" && (c.State == "FAILURE" || c.State == "ERROR"):
			b.WriteString("- " + oneLine(c.Context) + " (" + strings.ToLower(c.State) + ")\n")
		}
	}
	sections = appendSection(sections, "Failed CI checks", &b)

	return strings.Join(sections, ""), nil
}

// failedConclusions are the conclusions of a check run that the builder
// should look at.
var failedConclusions = map[string]bool{"FAILURE": true, "TIMED_OUT": true, "STARTUP_FAILURE": true, "CANCELLED": true}

// appendSection adds a section under heading if b has content, and empties b.
func appendSection(sections []string, heading string, b *strings.Builder) []string {
	defer b.Reset()
	if b.Len() == 0 {
		return sections
	}
	return append(sections, "## "+heading+"\n\n"+b.String()+"\n")
}

// reviewThreads reads every page of the PR's review threads.
func reviewThreads(ctx context.Context, dir, host, owner, repo string, number int) ([]thread, error) {
	var all []thread
	cursor := ""
	for range maxThreadPages {
		args := []string{"api", "graphql", "--hostname", host,
			"-f", "query=" + threadsQuery, "-f", "owner=" + owner, "-f", "name=" + repo, "-F", "number=" + strconv.Itoa(number)}
		if cursor != "" {
			args = append(args, "-f", "cursor="+cursor)
		}
		stdout, err := gh(ctx, dir, host, args...)
		if err != nil {
			return nil, err
		}
		var page struct {
			Errors []struct{ Message string }
			Data   struct {
				Repository *struct {
					PullRequest *struct {
						ReviewThreads struct {
							PageInfo struct {
								HasNextPage bool
								EndCursor   string
							}
							Nodes []thread
						}
					}
				}
			}
		}
		if err := json.Unmarshal([]byte(stdout), &page); err != nil {
			return nil, fmt.Errorf("gh api graphql: not JSON: %w", err)
		}
		if len(page.Errors) > 0 {
			var msgs []string
			for _, e := range page.Errors {
				msgs = append(msgs, e.Message)
			}
			return nil, fmt.Errorf("gh api graphql: %s", clip(oneLine(strings.Join(msgs, "; ")), 500))
		}
		if page.Data.Repository == nil || page.Data.Repository.PullRequest == nil {
			return nil, errors.New("gh api graphql: no such pull request")
		}
		threads := page.Data.Repository.PullRequest.ReviewThreads
		all = append(all, threads.Nodes...)
		if !threads.PageInfo.HasNextPage {
			return all, nil
		}
		if threads.PageInfo.EndCursor == "" || threads.PageInfo.EndCursor == cursor {
			return nil, errors.New("gh api graphql: the next page of review threads is not named")
		}
		cursor = threads.PageInfo.EndCursor
	}
	return nil, fmt.Errorf("more than %d pages of review threads", maxThreadPages)
}
