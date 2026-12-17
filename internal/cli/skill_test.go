package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// skillPath is where the skill is, in the HOME of the fixture.
func skillPath(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(home, ".bob", "skills", "factory", "SKILL.md")
}

func TestSkill(t *testing.T) {
	f := newFixture(t)
	path := skillPath(t)
	r := f.want(0, "skill")
	contains(t, r.stdout, "wrote "+path, "next task", "BOB_API_KEY")
	if got := readFile(t, path); got != skillText {
		t.Errorf("SKILL.md is not the embedded skill:\n%s", got)
	}
	for p, want := range map[string]os.FileMode{filepath.Dir(path): 0o700 | os.ModeDir, path: 0o600} {
		if info, err := os.Lstat(p); err != nil || info.Mode() != want {
			t.Errorf("%s: %v, %v; want mode %v", p, info.Mode(), err, want)
		}
	}
}

// The skill is not of one repo, so it is written wherever the user is.
func TestSkillOutsideARepo(t *testing.T) {
	f := newFixture(t)
	t.Chdir(t.TempDir())
	f.want(0, "skill")
	if !exists(skillPath(t)) {
		t.Error("no SKILL.md was written")
	}
}

func TestSkillNeverOverwrites(t *testing.T) {
	f := newFixture(t)
	path := skillPath(t)
	f.want(0, "skill")
	text := readFile(t, path)
	oneLineWith(t, f.want(1, "skill").stderr, path, "exists")
	if got := readFile(t, path); got != text {
		t.Errorf("it was overwritten:\n%s", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	for name, make := range map[string]func() error{
		"link": func() error { return os.Symlink(target, path) },
		"dir":  func() error { return os.Mkdir(path, 0o700) },
	} {
		if err := make(); err != nil {
			t.Fatal(err)
		}
		oneLineWith(t, f.want(1, "skill").stderr, path, "exists")
		if exists(target) {
			t.Errorf("%s: it was written through", name)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

// A file in the way of the skill's directory is not touched either.
func TestSkillDirectoryIsAFile(t *testing.T) {
	f := newFixture(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".bob", "skills", "factory")
	writeFile(t, dir, "mine")
	r := f.want(1, "skill")
	oneLineWith(t, r.stderr, dir)
	if got := readFile(t, dir); got != "mine" {
		t.Errorf("it was overwritten:\n%s", got)
	}
}

func TestSkillWithoutAHome(t *testing.T) {
	t.Setenv("HOME", "")
	oneLineWith(t, runMain(t.Context(), "skill").stderr, "HOME")
}

// The daily loop ends at the ready gate, and the TUI watches and steers.
func TestSkillTeachesReadyAndTUI(t *testing.T) {
	for _, want := range []string{"factory publish <id>", "factory tui", "`ready`", "steer"} {
		if !strings.Contains(skillText, want) {
			t.Errorf("the skill does not teach %q", want)
		}
	}
}

// The skill's description must fit what Bob loads from it.
func TestSkillDescriptionFits(t *testing.T) {
	parts := strings.SplitN(strings.TrimPrefix(skillText, "---\n"), "---", 2)
	if len(parts) != 2 {
		t.Fatalf("no frontmatter:\n%s", skillText)
	}
	frontmatter := parts[0]
	if !strings.Contains(frontmatter, "name: factory\n") {
		t.Errorf("no name in:\n%s", frontmatter)
	}
	i := strings.Index(frontmatter, "description:")
	if i < 0 {
		t.Fatalf("no description in:\n%s", frontmatter)
	}
	if n := len(frontmatter[i+len("description:"):]); n == 0 || n > 1024 {
		t.Errorf("description is %d bytes", n)
	}
}

func TestSkillCancelled(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := skillPath(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := runMain(ctx, "skill")
	if r.code != 1 || exists(path) {
		t.Errorf("%v", r)
	}
	oneLineWith(t, r.stderr, "stopped: no SKILL.md was written")
}

// One request of the user is one job and one PR: the manager splits the work,
// never Bob. A job that builds on another waits for it with --after.
func TestSkillTeachesOneTaskOneJob(t *testing.T) {
	for _, want := range []string{
		"One request of the user is one job",
		"Never split a request into several jobs",
		"One job ends in one PR",
		"only when the user asks for several separate PRs",
		"it sees no other job's work until",
		`factory add --after <id> "<feature>"`,
	} {
		if !strings.Contains(skillText, want) {
			t.Errorf("the skill does not teach %q", want)
		}
	}
}
