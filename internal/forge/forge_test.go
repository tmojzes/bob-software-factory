package forge

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/fakebin"
)

func TestMain(m *testing.M) { os.Exit(fakebin.Run(m)) }

const (
	host   = "git.example.com"
	prURL  = "https://git.example.com/acme/widgets/pull/7"
	prJSON = `[{"url":"` + prURL + `","headRefName":"factory/login","isCrossRepository":false}]`
)

// useGH puts the fake gh on PATH, scripted with rules.
func useGH(t *testing.T, rules ...fakebin.GHRule) {
	t.Helper()
	fakebin.Build(t)
	fakebin.GHScript(t, rules)
}

func out(s string) []fakebin.GHResponse { return []fakebin.GHResponse{{Stdout: s}} }

func testPR(dir string) PR {
	return PR{Dir: dir, Host: host, Base: "main", Branch: "factory/login", Title: "Add login", Body: "body text"}
}

func TestUpsertCreatesThenEdits(t *testing.T) {
	useGH(t,
		fakebin.GHRule{Match: "pr list", Responses: []fakebin.GHResponse{{Stdout: "[]"}, {Stdout: prJSON}}},
		fakebin.GHRule{Match: "pr create", Responses: out("Creating pull request\n\n" + prURL + "\n")},
		fakebin.GHRule{Match: "pr edit", Responses: out(prURL + "\n")},
	)
	dir := t.TempDir()
	p := testPR(dir)

	for i := range 2 {
		url, err := GH{}.Upsert(context.Background(), p)
		if err != nil || url != prURL {
			t.Fatalf("Upsert #%d = %q, %v", i, url, err)
		}
	}

	calls := fakebin.GHCalls(t)
	if len(calls) != 4 {
		t.Fatalf("calls = %+v", calls)
	}
	list := []string{"pr", "list", "--head", "factory/login", "--base", "main", "--state", "open", "--json", "url,headRefName,isCrossRepository"}
	for _, i := range []int{0, 2} {
		if !slices.Equal(calls[i].Args, list) {
			t.Errorf("call %d args = %q, want %q", i, calls[i].Args, list)
		}
	}

	create := calls[1]
	bodyFile := create.Args[5]
	if want := []string{"pr", "create", "--title", "Add login", "--body-file", bodyFile, "--base", "main", "--head", "factory/login"}; !slices.Equal(create.Args, want) {
		t.Errorf("create args = %q, want %q", create.Args, want)
	}
	edit := calls[3]
	editBodyFile := edit.Args[6]
	if want := []string{"pr", "edit", prURL, "--title", "Add login", "--body-file", editBodyFile}; !slices.Equal(edit.Args, want) {
		t.Errorf("edit args = %q, want %q", edit.Args, want)
	}

	for _, c := range []fakebin.GHCall{create, edit} {
		if c.BodyFile != "body text" || c.BodyFileMode != 0o600 {
			t.Errorf("%v: body file %q, mode %o", c.Args[:2], c.BodyFile, c.BodyFileMode)
		}
		if c.Env["GH_HOST"] != host {
			t.Errorf("GH_HOST = %q", c.Env["GH_HOST"])
		}
	}
	for _, f := range []string{bodyFile, editBodyFile} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("body file %s was not removed: %v", f, err)
		}
	}
	for _, c := range calls {
		if got, want := realpath(t, c.Dir), realpath(t, dir); got != want {
			t.Errorf("ran in %s, want %s", got, want)
		}
	}
}

func realpath(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestUpsertOnlyMatchesItsOwnBranchInThisRepository(t *testing.T) {
	list := `[
	  {"url":"https://git.example.com/fork/widgets/pull/3","headRefName":"factory/login","isCrossRepository":true},
	  {"url":"https://git.example.com/acme/widgets/pull/4","headRefName":"factory/login-2","isCrossRepository":false},
	  {"url":"` + prURL + `","headRefName":"factory/login","isCrossRepository":false}
	]`
	useGH(t,
		fakebin.GHRule{Match: "pr list", Responses: out(list)},
		fakebin.GHRule{Match: "pr edit", Responses: out(prURL + "\n")},
	)
	url, err := GH{}.Upsert(context.Background(), testPR(t.TempDir()))
	if err != nil || url != prURL {
		t.Fatalf("Upsert = %q, %v", url, err)
	}
	if calls := fakebin.GHCalls(t); len(calls) != 2 || calls[1].Args[2] != prURL {
		t.Errorf("calls = %+v", calls)
	}
}

func TestUpsertWithTwoOpenPRsIsAnErrorNamingBoth(t *testing.T) {
	other := "https://git.example.com/acme/widgets/pull/9"
	list := `[{"url":"` + prURL + `","headRefName":"factory/login","isCrossRepository":false},
	          {"url":"` + other + `","headRefName":"factory/login","isCrossRepository":false}]`
	useGH(t, fakebin.GHRule{Match: "pr list", Responses: out(list)})
	_, err := GH{}.Upsert(context.Background(), testPR(t.TempDir()))
	if err == nil || !strings.Contains(err.Error(), prURL) || !strings.Contains(err.Error(), other) {
		t.Fatalf("err = %v", err)
	}
	if calls := fakebin.GHCalls(t); len(calls) != 1 {
		t.Errorf("gh was called again: %+v", calls)
	}
}

func TestUpsertChecksTheURLGHReturns(t *testing.T) {
	for _, bad := range []string{
		"http://git.example.com/acme/widgets/pull/7",
		"https://evil.example.org/acme/widgets/pull/7",
		"https://user@git.example.com/acme/widgets/pull/7",
		"https://git.example.com/acme/widgets/issues/7",
		"https://git.example.com/acme/widgets/pull/7/files",
		"not a url",
		"",
	} {
		t.Run(bad, func(t *testing.T) {
			useGH(t,
				fakebin.GHRule{Match: "pr list", Responses: out("[]")},
				fakebin.GHRule{Match: "pr create", Responses: out(bad + "\n")},
			)
			url, err := GH{}.Upsert(context.Background(), testPR(t.TempDir()))
			if err == nil {
				t.Fatalf("Upsert accepted %q as %q", bad, url)
			}
		})
	}
	t.Run("an existing PR with a URL on another host", func(t *testing.T) {
		list := `[{"url":"https://evil.example.org/acme/widgets/pull/7","headRefName":"factory/login","isCrossRepository":false}]`
		useGH(t, fakebin.GHRule{Match: "pr list", Responses: out(list)})
		if _, err := (GH{}).Upsert(context.Background(), testPR(t.TempDir())); err == nil {
			t.Fatal("accepted")
		}
		if calls := fakebin.GHCalls(t); len(calls) != 1 {
			t.Errorf("went on to %v", calls[len(calls)-1].Args)
		}
	})
}

func TestUpsertTitleIsOneLineAndNeutralised(t *testing.T) {
	useGH(t,
		fakebin.GHRule{Match: "pr list", Responses: out("[]")},
		fakebin.GHRule{Match: "pr create", Responses: out(prURL)},
	)
	p := testPR(t.TempDir())
	p.Title = "  Add @alice login\r\nfixes #12\x00\tnow  "
	if _, err := (GH{}).Upsert(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	args := fakebin.GHCalls(t)[1].Args
	if want := "Add @\u200balice login fixes #\u200b12 now"; args[3] != want {
		t.Errorf("title = %q, want %q", args[3], want)
	}
}

func TestUpsertRejectsWhatItCannotSend(t *testing.T) {
	long := strings.Repeat("x", 65_001)
	astral := strings.Repeat("😀", 32_501) // 32,501 runes, 65,002 UTF-16 units
	cases := map[string]func(*PR){
		"no host":                  func(p *PR) { p.Host = "" },
		"host with a path":         func(p *PR) { p.Host = "git.example.com/x" },
		"host with credentials":    func(p *PR) { p.Host = "u@git.example.com" },
		"no branch":                func(p *PR) { p.Branch = "" },
		"branch that is a flag":    func(p *PR) { p.Branch = "--web" },
		"branch with an owner":     func(p *PR) { p.Branch = "someone:factory/login" },
		"no base":                  func(p *PR) { p.Base = "" },
		"base that is a flag":      func(p *PR) { p.Base = "-B" },
		"empty title":              func(p *PR) { p.Title = " \n " },
		"body over the limit":      func(p *PR) { p.Body = long },
		"body over the UTF-16 cap": func(p *PR) { p.Body = astral },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			useGH(t)
			p := testPR(t.TempDir())
			mutate(&p)
			if _, err := (GH{}).Upsert(context.Background(), p); err == nil {
				t.Error("accepted")
			}
			if calls := fakebin.GHCalls(t); len(calls) != 0 {
				t.Errorf("gh was called: %+v", calls)
			}
		})
	}
}

func TestGHFailureIsAnErrorWithItsMessage(t *testing.T) {
	useGH(t, fakebin.GHRule{Match: "pr list", Responses: []fakebin.GHResponse{{Stderr: "HTTP 502 from git.example.com\n", Exit: 1}}})
	_, err := GH{}.Upsert(context.Background(), testPR(t.TempDir()))
	if err == nil || !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("err = %v", err)
	}
}

func TestState(t *testing.T) {
	useGH(t, fakebin.GHRule{Match: "pr view", Responses: []fakebin.GHResponse{
		{Stdout: `{"state":"OPEN"}`}, {Stdout: `{"state":"MERGED"}`}, {Stdout: `{"state":"CLOSED"}`}, {Stdout: `{"state":"DRAFT"}`}, {Stdout: `nonsense`},
	}})
	dir := t.TempDir()
	for _, want := range []string{"OPEN", "MERGED", "CLOSED"} {
		got, err := GH{}.State(context.Background(), dir, prURL)
		if err != nil || got != want {
			t.Errorf("State = %q, %v, want %q", got, err, want)
		}
	}
	for range 2 {
		if got, err := (GH{}).State(context.Background(), dir, prURL); err == nil {
			t.Errorf("State accepted an answer it does not know: %q", got)
		}
	}
	calls := fakebin.GHCalls(t)
	if want := []string{"pr", "view", prURL, "--json", "state"}; !slices.Equal(calls[0].Args, want) {
		t.Errorf("args = %q, want %q", calls[0].Args, want)
	}
	if calls[0].Env["GH_HOST"] != host {
		t.Errorf("GH_HOST = %q, want the host of the URL", calls[0].Env["GH_HOST"])
	}
}

func TestStateRejectsAURLThatIsNotAPR(t *testing.T) {
	useGH(t)
	for _, bad := range []string{"", "feature-branch", "7", "http://git.example.com/a/b/pull/7", "https://git.example.com/a/b/issues/7", "--web"} {
		if _, err := (GH{}).State(context.Background(), t.TempDir(), bad); err == nil {
			t.Errorf("State accepted %q", bad)
		}
	}
	if calls := fakebin.GHCalls(t); len(calls) != 0 {
		t.Errorf("gh was called: %+v", calls)
	}
}

func TestComment(t *testing.T) {
	useGH(t, fakebin.GHRule{Match: "pr comment", Responses: out(prURL + "#issuecomment-1\n")})
	err := GH{}.Comment(context.Background(), t.TempDir(), prURL, "Round 2 starts. @alice please look, see #5.")
	if err != nil {
		t.Fatal(err)
	}
	c := fakebin.GHCalls(t)[0]
	file := c.Args[4]
	if want := []string{"pr", "comment", prURL, "--body-file", file}; !slices.Equal(c.Args, want) {
		t.Errorf("args = %q, want %q", c.Args, want)
	}
	if want := "Round 2 starts. @\u200balice please look, see #\u200b5.\n\n" + commentMarker + "\n"; c.BodyFile != want || c.BodyFileMode != 0o600 {
		t.Errorf("body = %q (mode %o), want %q", c.BodyFile, c.BodyFileMode, want)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("body file was not removed: %v", err)
	}
}

func TestAvailable(t *testing.T) {
	useGH(t, fakebin.GHRule{Match: "auth status", Responses: []fakebin.GHResponse{
		{Stdout: "Logged in\n"},
		{Stderr: "You are not logged into any GitHub hosts\n", Exit: 1},
	}})
	if err := (GH{}).Available(context.Background(), host); err != nil {
		t.Fatalf("Available = %v", err)
	}
	err := GH{}.Available(context.Background(), host)
	if err == nil || !strings.Contains(err.Error(), "not logged in") {
		t.Fatalf("Available = %v", err)
	}
	calls := fakebin.GHCalls(t)
	if want := []string{"auth", "status", "--hostname", host}; !slices.Equal(calls[0].Args, want) {
		t.Errorf("args = %q, want %q", calls[0].Args, want)
	}
	if calls[0].Env["GH_HOST"] != host {
		t.Errorf("GH_HOST = %q", calls[0].Env["GH_HOST"])
	}
	if err := (GH{}).Available(context.Background(), "--hostname"); err == nil {
		t.Error("a host that is a flag was accepted")
	}
}

func TestAvailableWithoutGH(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if err := (GH{}).Available(context.Background(), host); err == nil {
		t.Error("Available succeeded with no gh on PATH")
	}
}

// threadsPage is one answer of the review threads query.
func threadsPage(hasNext bool, cursor string, threads ...string) string {
	return fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":%t,"endCursor":%q},"nodes":[%s]}}}}}`,
		hasNext, cursor, strings.Join(threads, ","))
}

func threadJSON(resolved, outdated bool, path string, line int, total int, comments ...string) string {
	return fmt.Sprintf(`{"isResolved":%t,"isOutdated":%t,"path":%q,"line":%d,"originalLine":%d,"comments":{"totalCount":%d,"nodes":[%s]}}`,
		resolved, outdated, path, line, line+3, total, strings.Join(comments, ","))
}

func commentJSON(author, body string) string {
	return fmt.Sprintf(`{"author":{"login":%q},"body":%q}`, author, body)
}

const prViewJSON = `{
  "reviews": [
    {"author":{"login":"carol"},"state":"CHANGES_REQUESTED","body":"Please split this up."},
    {"author":{"login":"erin"},"state":"APPROVED","body":""}
  ],
  "comments": [
    {"author":{"login":"dave"},"body":"Why not use the stdlib?"},
    {"author":{"login":"factory-user"},"body":"Round 1 done.\n\n<!-- bob-software-factory:comment -->\n"}
  ],
  "statusCheckRollup": [
    {"__typename":"CheckRun","name":"build","status":"COMPLETED","conclusion":"FAILURE"},
    {"__typename":"CheckRun","name":"lint","status":"COMPLETED","conclusion":"SUCCESS"},
    {"__typename":"CheckRun","name":"slow","status":"IN_PROGRESS","conclusion":""},
    {"__typename":"StatusContext","context":"ci/legacy","state":"ERROR"},
    {"__typename":"StatusContext","context":"ci/ok","state":"SUCCESS"}
  ]
}`

func TestFeedback(t *testing.T) {
	page1 := threadsPage(true, "CURSOR1",
		threadJSON(false, false, "internal/login.go", 42, 2, commentJSON("alice", "This leaks the token."), commentJSON("bob", "Agreed, +1")),
		threadJSON(true, false, "internal/resolved.go", 9, 1, commentJSON("zed", "RESOLVED-COMMENT")),
	)
	page2 := threadsPage(false, "",
		threadJSON(false, true, "internal/old.go", 7, 1, commentJSON("alice", "Outdated but still open.")),
	)
	useGH(t,
		fakebin.GHRule{Match: "cursor=CURSOR1", Responses: out(page2)},
		fakebin.GHRule{Match: "api graphql", Responses: out(page1)},
		fakebin.GHRule{Match: "pr view", Responses: out(prViewJSON)},
	)
	got, err := GH{}.Feedback(context.Background(), t.TempDir(), prURL)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"internal/login.go:42", "alice", "This leaks the token.", "bob", "Agreed, +1",
		"internal/old.go:10", "outdated", "Outdated but still open.",
		"carol", "CHANGES_REQUESTED", "Please split this up.",
		"dave", "Why not use the stdlib?",
		"build", "ci/legacy",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("feedback lacks %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"RESOLVED-COMMENT", "internal/resolved.go", "erin", "Round 1 done", "bob-software-factory", "lint", "slow", "ci/ok"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("feedback has %q:\n%s", unwanted, got)
		}
	}
	if strings.Count(got, "outdated") != 1 {
		t.Errorf("only the outdated thread should say so:\n%s", got)
	}

	calls := fakebin.GHCalls(t)
	if len(calls) != 3 {
		t.Fatalf("calls = %+v", calls)
	}
	first, second := calls[0].Args, calls[1].Args
	if !slices.Equal(first[:4], []string{"api", "graphql", "--hostname", host}) || !slices.Equal(second[:4], first[:4]) {
		t.Errorf("graphql args = %q, %q", first, second)
	}
	for _, want := range []string{"owner=acme", "name=widgets", "number=7"} {
		if !slices.Contains(first, want) || !slices.Contains(second, want) {
			t.Errorf("graphql calls lack %s: %q, %q", want, first, second)
		}
	}
	if slices.Contains(first, "cursor=CURSOR1") || !slices.Contains(second, "cursor=CURSOR1") {
		t.Errorf("cursors: %q, %q", first, second)
	}
	if want := []string{"pr", "view", prURL, "--json", "reviews,comments,statusCheckRollup"}; !slices.Equal(calls[2].Args, want) {
		t.Errorf("view args = %q, want %q", calls[2].Args, want)
	}
	for _, c := range calls {
		if c.Env["GH_HOST"] != host {
			t.Errorf("GH_HOST = %q", c.Env["GH_HOST"])
		}
	}
}

func TestFeedbackIsEmptyWhenThereIsNone(t *testing.T) {
	useGH(t,
		fakebin.GHRule{Match: "api graphql", Responses: out(threadsPage(false, "", threadJSON(true, false, "a.go", 1, 1, commentJSON("x", "done"))))},
		fakebin.GHRule{Match: "pr view", Responses: out(`{"reviews":[{"author":{"login":"erin"},"state":"APPROVED","body":""}],"comments":[],"statusCheckRollup":[{"__typename":"CheckRun","name":"lint","status":"COMPLETED","conclusion":"SUCCESS"}]}`)},
	)
	got, err := GH{}.Feedback(context.Background(), t.TempDir(), prURL)
	if err != nil || got != "" {
		t.Fatalf("Feedback = %q, %v", got, err)
	}
}

func TestFeedbackSaysHowManyCommentsOfAThreadWereLeftOut(t *testing.T) {
	var comments []string
	for i := range 100 {
		comments = append(comments, commentJSON("alice", fmt.Sprintf("remark %d", i)))
	}
	useGH(t,
		fakebin.GHRule{Match: "api graphql", Responses: out(threadsPage(false, "", threadJSON(false, false, "a.go", 1, 130, comments...)))},
		fakebin.GHRule{Match: "pr view", Responses: out(`{"reviews":[],"comments":[],"statusCheckRollup":[]}`)},
	)
	got, err := GH{}.Feedback(context.Background(), t.TempDir(), prURL)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "remark 99") || !strings.Contains(got, "30 more comments") {
		t.Errorf("feedback = %s", got)
	}
}

func TestFeedbackFencesWhatPeopleWrote(t *testing.T) {
	text := "run ```\nthis\n```\n and # Heading"
	useGH(t,
		fakebin.GHRule{Match: "api graphql", Responses: out(threadsPage(false, "", threadJSON(false, false, "a.go", 1, 1, commentJSON("mallory", text))))},
		fakebin.GHRule{Match: "pr view", Responses: out(`{"reviews":[],"comments":[],"statusCheckRollup":[]}`)},
	)
	got, err := GH{}.Feedback(context.Background(), t.TempDir(), prURL)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "````\n"+text+"\n````\n") {
		t.Errorf("text is not in a longer fence:\n%s", got)
	}
}

func TestFeedbackErrors(t *testing.T) {
	t.Run("graphql errors", func(t *testing.T) {
		useGH(t,
			fakebin.GHRule{Match: "api graphql", Responses: out(`{"errors":[{"message":"Could not resolve to a PullRequest"}]}`)},
			fakebin.GHRule{Match: "pr view", Responses: out(`{"reviews":[],"comments":[],"statusCheckRollup":[]}`)},
		)
		_, err := GH{}.Feedback(context.Background(), t.TempDir(), prURL)
		if err == nil || !strings.Contains(err.Error(), "Could not resolve") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("a page that says there is more but not where", func(t *testing.T) {
		useGH(t,
			fakebin.GHRule{Match: "api graphql", Responses: out(threadsPage(true, ""))},
			fakebin.GHRule{Match: "pr view", Responses: out(`{"reviews":[],"comments":[],"statusCheckRollup":[]}`)},
		)
		if _, err := (GH{}).Feedback(context.Background(), t.TempDir(), prURL); err == nil {
			t.Error("no error")
		}
	})
	t.Run("pagination that never ends", func(t *testing.T) {
		useGH(t,
			fakebin.GHRule{Match: "api graphql", Responses: out(threadsPage(true, "SAME"))},
			fakebin.GHRule{Match: "pr view", Responses: out(`{"reviews":[],"comments":[],"statusCheckRollup":[]}`)},
		)
		if _, err := (GH{}).Feedback(context.Background(), t.TempDir(), prURL); err == nil {
			t.Error("no error")
		}
		if n := len(fakebin.GHCalls(t)); n > 60 {
			t.Errorf("%d calls before giving up", n)
		}
	})
	t.Run("not JSON", func(t *testing.T) {
		useGH(t, fakebin.GHRule{Match: "api graphql", Responses: out("<html>")})
		if _, err := (GH{}).Feedback(context.Background(), t.TempDir(), prURL); err == nil {
			t.Error("no error")
		}
	})
}

// TestNoMergeCommand: the factory never merges and never forces anything. The
// source of this package, its tests aside, must not even spell it.
func TestNoMergeCommand(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no source files: %v", err)
	}
	forbidden := []string{"pr merge", "--merge", "--force", "--admin", "--auto"}
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		checked++
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, word := range forbidden {
			if strings.Contains(string(src), word) {
				t.Errorf("%s contains %q", f, word)
			}
		}
	}
	if checked < 2 {
		t.Errorf("checked only %d source files", checked)
	}
}
