package forge

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tmojzes/bob-software-factory/internal/fakebin"
)

func TestUpsertTitleFitsGitHubsLimit(t *testing.T) {
	for name, title := range map[string]string{
		"long":   strings.Repeat("x", 300),
		"exact":  strings.Repeat("x", 256),
		"astral": strings.Repeat("😀", 200), // 400 UTF-16 units
		"refs":   strings.Repeat("@a #1 ", 100),
	} {
		t.Run(name, func(t *testing.T) {
			useGH(t,
				fakebin.GHRule{Match: "pr list", Responses: out("[]")},
				fakebin.GHRule{Match: "pr create", Responses: out(prURL)},
			)
			p := testPR(t.TempDir())
			p.Title = title
			if _, err := (GH{}).Upsert(context.Background(), p); err != nil {
				t.Fatal(err)
			}
			got := fakebin.GHCalls(t)[1].Args[3]
			if n := size(got); n > 256 || utf8.RuneCountInString(got) > 256 || !utf8.ValidString(got) || got == "" {
				t.Errorf("title has %d UTF-16 units: %q", n, got)
			}
		})
	}
}

func TestCommentKeepsTextInert(t *testing.T) {
	useGH(t, fakebin.GHRule{Match: "pr comment", Responses: out("")})
	text := "Round 2: @alice fixes #3 <!-- hidden\n```\n@bob #4 & <b>x</b>\n```\ncloses https://git.example.com/acme/widgets/issues/1\n- <details>"
	if err := (GH{}).Comment(context.Background(), t.TempDir(), prURL, text); err != nil {
		t.Fatal(err)
	}
	body := fakebin.GHCalls(t)[0].BodyFile
	if !strings.HasSuffix(body, "\n\n"+commentMarker+"\n") {
		t.Errorf("the marker is not last: %q", body)
	}
	text = strings.TrimSuffix(body, "\n\n"+commentMarker+"\n")
	if m := risky.FindString(text); m != "" {
		t.Errorf("text can notify or link (%q), fenced or not:\n%s", m, text)
	}
	if m := closing.FindString(text); m != "" {
		t.Errorf("a closing reference survives: %q\n%s", m, text)
	}
	if strings.Contains(text, "<") || !strings.Contains(text, "&amp;") {
		t.Errorf("HTML is not escaped:\n%s", text)
	}
}

// forbiddenInSource are spellings of a merge or a forced push. A call to gh
// passes its arguments one by one, so the check looks at each string literal.
var forbiddenInSource = []string{"pr merge", "mergePullRequest", "/merge", "--merge", "--force"}

// mergeViolations parses the Go file at path and lists its string literals
// that are `merge` or contain one of the forbidden spellings.
func mergeViolations(path string) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, err
	}
	var found []string
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		s, err := strconv.Unquote(lit.Value)
		if err != nil {
			s = lit.Value
		}
		bad := strings.EqualFold(strings.TrimSpace(s), "merge")
		for _, word := range forbiddenInSource {
			bad = bad || strings.Contains(s, word)
		}
		if bad {
			found = append(found, fset.Position(lit.Pos()).String()+": "+lit.Value)
		}
		return true
	})
	return found, nil
}

// TestNoMergeCommand: the factory never merges and never forces anything. No
// string in the package's source, its tests aside, may name it.
func TestNoMergeCommand(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var checked []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		checked = append(checked, f)
		found, err := mergeViolations(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range found {
			t.Errorf("the source names a merge or a force: %s", v)
		}
	}
	for _, want := range []string{"forge.go", "feedback.go", "body.go"} {
		if !slices.Contains(checked, want) {
			t.Errorf("%s was not checked (checked %v)", want, checked)
		}
	}
}

// TestNoMergeCommandSeesAMerge shows that the check can fail: it must catch a
// merge however the arguments are split or spelt.
func TestNoMergeCommandSeesAMerge(t *testing.T) {
	cases := map[string]string{
		"separate arguments": `[]string{"pr", "merge", url}`,
		"one string":         `"gh pr merge " + url`,
		"flag":               `[]string{"pr", "edit", "--merge"}`,
		"raw string":         "`gh pr merge`",
		"force push":         `[]string{"push", "--force-with-lease"}`,
		"API call":           `"repos/o/r/pulls/7/merge"`,
		"GraphQL":            `"mutation { mergePullRequest(input: {}) { clientMutationId } }"`,
		"upper case":         `[]string{"pr", "Merge"}`,
	}
	for name, expr := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "planted.go")
			src := "package forge\n\nvar url = \"u\"\n\nvar _ = " + expr + "\n"
			if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
				t.Fatal(err)
			}
			found, err := mergeViolations(path)
			if err != nil || len(found) == 0 {
				t.Errorf("not caught: %v, %v", found, err)
			}
		})
	}
	t.Run("innocent source passes", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "fine.go")
		src := "package forge\n\n// merge is only a word in a comment\nvar _ = []string{\"pr\", \"edit\", \"merged\"}\n"
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		if found, err := mergeViolations(path); err != nil || len(found) != 0 {
			t.Errorf("found %v, %v", found, err)
		}
	})
}
