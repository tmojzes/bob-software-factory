package gitx

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/proc"
)

// Whatever a clone has in it, the program's git commands in it change nothing
// elsewhere. In each case they once did, or never ended.
func TestNothingOutsideTheCloneIsChanged(t *testing.T) {
	symbolic := func(t *testing.T, c *Clone, ref, target string) {
		writeFile(t, filepath.Join(c.Dir, ".git", ref), "ref: "+target+"\n")
	}
	// The victim's branch x is the clone's commit.
	for name, damage := range map[string]func(t *testing.T, f *fixture, c *Clone, victim string) error{
		"fast-forward through hooks": func(t *testing.T, _ *fixture, c *Clone, victim string) error {
			symbolic(t, c, "refs/heads/"+job, "hooks/refs/heads/x")
			return os.Symlink(filepath.Join(victim, ".git"), filepath.Join(c.Dir, ".git", "hooks"))
		},
		"fast-forward through a link in hooks": func(t *testing.T, _ *fixture, c *Clone, victim string) error {
			symbolic(t, c, "refs/heads/"+job, "hooks/v/refs/heads/x")
			return errors.Join(os.Mkdir(filepath.Join(c.Dir, ".git", "hooks"), 0o700),
				os.Symlink(filepath.Join(victim, ".git"), filepath.Join(c.Dir, ".git", "hooks", "v")))
		},
		"fetch through hooks": func(t *testing.T, _ *fixture, c *Clone, victim string) error {
			symbolic(t, c, baseRef, "hooks/refs/heads/x")
			return os.Symlink(filepath.Join(victim, ".git"), filepath.Join(c.Dir, ".git", "hooks"))
		},
		"pipe": func(t *testing.T, _ *fixture, c *Clone, _ string) error {
			symbolic(t, c, baseRef, "hooks")
			return syscall.Mkfifo(filepath.Join(c.Dir, ".git", "hooks"), 0o600)
		},
		"reflog with another name": func(t *testing.T, _ *fixture, c *Clone, victim string) error {
			path := filepath.Join(c.Dir, ".git", "logs", "HEAD")
			return errors.Join(os.Remove(path), os.Link(filepath.Join(victim, "a.txt"), path))
		},
		// Git merges the tables and removes those it has merged.
		"table of refs": func(t *testing.T, _ *fixture, c *Clone, victim string) error {
			r := c.repo()
			if _, err := r.output(t.Context(), "refs", "migrate", "--ref-format=reftable"); err != nil {
				t.Skip(err)
			}
			dir := filepath.Join(c.Dir, ".git", "reftable")
			list := filepath.Join(dir, "tables.list")
			table := strings.TrimSpace(readFile(t, list))
			writeFile(t, list, "../../../victim/table.ref\n")
			return os.Rename(filepath.Join(dir, table), filepath.Join(victim, "table.ref"))
		},
		// The recorded path of a conflict is where git writes its resolution.
		"recorded resolution": func(t *testing.T, _ *fixture, c *Clone, victim string) error {
			git(t, c.Dir, "config", "rerere.enabled", "true")
			git(t, c.Dir, "checkout", "--quiet", "-b", "x")
			commit(t, c.Dir, "q.txt", "one\n")
			git(t, c.Dir, "checkout", "--quiet", "-b", "y", job)
			commit(t, c.Dir, "q.txt", "two\n")
			if _, err := (repo{dir: c.Dir}).run(t.Context(), "merge", "--quiet", "x"); err != nil {
				return err
			}
			recorded := filepath.Join(c.Dir, ".git", "MERGE_RR")
			id, _, _ := strings.Cut(readFile(t, recorded), "\t")
			writeFile(t, filepath.Join(victim, "conflict.txt"), readFile(t, filepath.Join(c.Dir, "q.txt")))
			writeFile(t, filepath.Join(c.Dir, "q.txt"), "resolved\n")
			git(t, c.Dir, "add", "q.txt")
			git(t, c.Dir, "commit", "--quiet", "-m", "resolved")
			git(t, c.Dir, "checkout", "--quiet", job)
			writeFile(t, filepath.Join(c.Dir, "Taskfile.yml"), "mine\n")
			git(t, c.Dir, "stash", "--quiet")
			writeFile(t, filepath.Join(c.Dir, ".git", "MERGE_AUTOSTASH"), git(t, c.Dir, "rev-parse", "stash")+"\n")
			writeFile(t, recorded, id+"\t../victim/conflict.txt\x00")
			return nil
		},
		"cookies": func(t *testing.T, f *fixture, c *Clone, victim string) error {
			git(t, c.Dir, "config", "fetch.bundleURI", server(t)+"/x")
			git(t, c.Dir, "config", "http.cookieFile", filepath.Join(victim, "a.txt"))
			git(t, c.Dir, "config", "http.saveCookies", "true")
			return nil
		},
		"links in the working tree": func(t *testing.T, _ *fixture, c *Clone, victim string) error {
			writeFile(t, filepath.Join(c.Dir, ".git", "info", "exclude"), "added\nchanged\n")
			git(t, c.Dir, "config", "core.symlinks", "false")
			git(t, c.Dir, "config", "core.trustctime", "false")
			git(t, c.Dir, "config", "core.checkStat", "minimal")
			return errors.Join(os.RemoveAll(filepath.Join(c.Dir, "changed")),
				os.Symlink(victim, filepath.Join(c.Dir, "changed")), os.Symlink(victim, filepath.Join(c.Dir, "added")))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.upstream("changed/a.txt", "a\n")
			f.fetch()
			c := f.clone()
			commit(t, c.Dir, "mine.txt", "mine\n")
			f.upstream("Taskfile.yml", "theirs\n")
			f.upstream("added/a.txt", "theirs\n")
			f.upstream("changed/a.txt", "theirs\n")
			f.fetch()
			v, _ := f.merged(c)
			head := git(t, v.Dir, "rev-parse", "HEAD")

			victim := filepath.Join(f.root, "victim")
			git(t, f.root, "init", "--quiet", victim)
			commit(t, victim, "a.txt", "a\n")
			git(t, victim, "fetch", "--quiet", c.Dir, job+":refs/heads/x")
			if err := damage(t, f, c, victim); err != nil {
				t.Fatal(err)
			}
			old := gitTimeout
			gitTimeout = 20 * time.Second
			t.Cleanup(func() { gitTimeout = old })
			before := snapshot(t, victim)
			for _, step := range []struct {
				name string
				do   func() error
			}{
				{"RemoveStaleLocks", func() error { return c.RemoveStaleLocks(t.Context()) }},
				{"Dirty", func() error { _, err := c.Dirty(t.Context()); return err }},
				{"Refresh", func() error { return c.Refresh(t.Context(), f.owner, v, false) }},
				{"FetchJob", func() error { _, err := v.FetchJob(t.Context(), c, job); return err }},
				{"FastForward", func() error { return c.FastForward(t.Context(), v, head) }},
			} {
				err := step.do()
				if err != nil && !errors.Is(err, ErrClone) || errors.Is(err, proc.ErrTimeout) {
					t.Errorf("%s: %v", step.name, err)
				}
				after := snapshot(t, victim)
				for path := range after {
					if after[path] != before[path] {
						t.Errorf("%s (%v): %s is now %q", step.name, err, path, after[path])
					}
				}
				for path := range before {
					if _, ok := after[path]; !ok {
						t.Errorf("%s (%v): %s is gone", step.name, err, path)
					}
				}
				before = after
			}
		})
	}
}

// server sets a cookie. Nobody may ask it.
func server(t *testing.T) string {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a request for %s", r.URL)
		http.SetCookie(w, &http.Cookie{Name: "a", Value: "b", MaxAge: 1000, Path: "/"})
		fmt.Fprint(w, "001e# service=git-upload-pack\n00000000")
	}))
	t.Cleanup(s.Close)
	return s.URL
}

// A clone takes commits only from the repository that the program names.
func TestCloneContactsNobody(t *testing.T) {
	for name, set := range map[string]func(t *testing.T, c *Clone, v *Checkout){
		"another URL": func(t *testing.T, c *Clone, v *Checkout) {
			git(t, c.Dir, "config", "url."+server(t)+"/x.insteadOf", v.Dir)
			git(t, c.Dir, "config", "protocol.http.allow", "always")
		},
		"another program": func(t *testing.T, c *Clone, v *Checkout) {
			git(t, c.Dir, "config", "url.ext::touch ran %S .insteadOf", v.Dir)
			git(t, c.Dir, "config", "protocol.ext.allow", "always")
		},
		"bundle": func(t *testing.T, c *Clone, _ *Checkout) { git(t, c.Dir, "config", "fetch.bundleURI", server(t)+"/x") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			c := f.clone()
			commit(t, c.Dir, "a.txt", "a\n")
			v, _ := f.merged(c)
			set(t, c, v)
			if err := c.Refresh(t.Context(), f.owner, v, false); err != nil && !errors.Is(err, ErrClone) {
				t.Error(err)
			}
			if _, err := os.Lstat(filepath.Join(c.Dir, "ran")); err == nil {
				t.Error("it ran")
			}
		})
	}
}
