package gitx

import (
	"errors"
	"fmt"
	"maps"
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

// Whatever a clone has in it, what the program does with it changes nothing in
// it or elsewhere. In each case it once did, or never ended.
func TestNothingIsChangedByAClone(t *testing.T) {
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
			git(t, c.Dir, "refs", "migrate", "--ref-format=reftable")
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
		"commondir": func(t *testing.T, _ *fixture, c *Clone, victim string) error {
			writeFile(t, filepath.Join(c.Dir, ".git", "commondir"), filepath.Join(victim, ".git")+"\n")
			return nil
		},
		"alternates": func(t *testing.T, _ *fixture, c *Clone, victim string) error {
			writeFile(t, filepath.Join(c.Dir, ".git", "objects", "info", "alternates"), filepath.Join(victim, ".git", "objects")+"\n")
			return nil
		},
		"links for all": func(t *testing.T, _ *fixture, c *Clone, victim string) error {
			for _, name := range []string{"config", "refs", "objects", "index", "packed-refs", "logs", "info"} {
				path := filepath.Join(c.Dir, ".git", name)
				if err := errors.Join(os.RemoveAll(path), os.Symlink(filepath.Join(victim, ".git", name), path)); err != nil {
					return err
				}
			}
			return nil
		},
		"link for the repository": func(t *testing.T, _ *fixture, c *Clone, victim string) error {
			path := filepath.Join(c.Dir, ".git")
			return errors.Join(os.RemoveAll(path), os.Symlink(filepath.Join(victim, ".git"), path))
		},
		"file for the repository": func(t *testing.T, _ *fixture, c *Clone, victim string) error {
			path := filepath.Join(c.Dir, ".git")
			return errors.Join(os.RemoveAll(path), os.WriteFile(path, []byte("gitdir: "+filepath.Join(victim, ".git")), 0o600))
		},
		"embedded repository": func(t *testing.T, _ *fixture, c *Clone, victim string) error {
			git(t, c.Dir, "clone", "--quiet", victim, "sub")
			git(t, c.Dir, "add", "sub")
			git(t, c.Dir, "commit", "--quiet", "-m", "sub")
			path := filepath.Join(c.Dir, "sub", ".git")
			return errors.Join(os.RemoveAll(path), os.WriteFile(path, []byte("gitdir: "+filepath.Join(victim, ".git")), 0o600),
				// So that git would refresh the index if it looked.
				os.Chtimes(filepath.Join(victim, "a.txt"), time.Unix(1e9, 0), time.Unix(1e9, 0)))
		},
		"embedded table of refs": func(t *testing.T, _ *fixture, c *Clone, victim string) error {
			sub := filepath.Join(c.Dir, "sub")
			git(t, c.Dir, "init", "--quiet", "--ref-format=reftable", "sub")
			git(t, sub, "commit", "--quiet", "--allow-empty", "-m", "sub")
			git(t, c.Dir, "add", "sub")
			git(t, c.Dir, "commit", "--quiet", "-m", "sub")
			dir := filepath.Join(sub, ".git", "reftable")
			list := filepath.Join(dir, "tables.list")
			table, _, _ := strings.Cut(readFile(t, list), "\n")
			writeFile(t, list, "../../../../victim/table.ref\n")
			return os.Rename(filepath.Join(dir, table), filepath.Join(victim, "table.ref"))
		},
		"settings that write": func(t *testing.T, _ *fixture, c *Clone, victim string) error {
			for _, setting := range []string{"fetch.writeCommitGraph", "core.commitGraph", "gc.writeCommitGraph", "pack.writeBitmaps", "repack.writeBitmaps",
				"core.logAllRefUpdates", "receive.autogc", "core.splitIndex", "core.untrackedCache", "trace2.eventTarget", "trace2.normalTarget"} {
				value := "true"
				if strings.HasPrefix(setting, "trace2") {
					value = filepath.Join(victim, "a.txt")
				}
				git(t, c.Dir, "config", setting, value)
			}
			return nil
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
			v := f.checkout()
			work, err := v.FetchJob(t.Context(), c, job)
			if err != nil {
				t.Fatal(err)
			}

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
			all := func() map[string]string {
				files := snapshot(t, victim)
				maps.Copy(files, snapshot(t, c.Dir))
				return files
			}
			before := all()
			for _, step := range []struct {
				name string
				do   func() error
			}{
				{"RemoveStaleLocks", c.RemoveStaleLocks},
				{"Branch", func() error { _, err := c.Branch(); return err }},
				{"Tip", func() error { _, err := c.Tip(t.Context(), job); return err }},
				{"FetchJob", func() error { _, err := v.FetchJob(t.Context(), c, job); return err }},
				{"Uncommitted", func() error { _, err := v.Uncommitted(t.Context(), c, work); return err }},
			} {
				err := step.do()
				if err != nil && !errors.Is(err, ErrClone) || errors.Is(err, proc.ErrTimeout) {
					t.Errorf("%s: %v", step.name, err)
				}
				after := all()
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

// What a clone lacks is not fetched from where it says.
func TestCloneContactsNobody(t *testing.T) {
	for name, url := range map[string]func(t *testing.T) string{
		"server":  func(t *testing.T) string { return server(t) + "/x" },
		"program": func(*testing.T) string { return "ext::touch ran %S" },
		"copy":    func(*testing.T) string { return ".git/src" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			c := f.clone()
			commit(t, c.Dir, "a.txt", "a\n")
			work := git(t, c.Dir, "rev-parse", "HEAD")
			git(t, c.Dir, "clone", "--quiet", "--bare", "--no-hardlinks", ".", ".git/src")
			for key, value := range map[string]string{"core.repositoryFormatVersion": "1", "extensions.partialClone": "x", "remote.x.promisor": "true",
				"remote.x.url": url(t), "protocol.allow": "always", "uploadpack.allowFilter": "true"} {
				git(t, c.Dir, "config", key, value)
			}
			tree := git(t, c.Dir, "rev-parse", "HEAD^{tree}")
			if err := os.Remove(filepath.Join(c.Dir, ".git", "objects", tree[:2], tree[2:])); err != nil {
				t.Fatal(err)
			}
			before := snapshot(t, c.Dir)
			if tip, err := c.Tip(t.Context(), job); tip != work || err != nil {
				t.Errorf("Tip: %q, %v", tip, err)
			}
			v := f.checkout()
			if _, err := v.FetchJob(t.Context(), c, job); !errors.Is(err, ErrClone) {
				t.Errorf("FetchJob: %v", err)
			}
			if _, err := v.Uncommitted(t.Context(), c, work); !errors.Is(err, ErrClone) {
				t.Errorf("Uncommitted: %v", err)
			}
			if after := snapshot(t, c.Dir); !maps.Equal(before, after) {
				t.Errorf("before:\n%q\nafter:\n%q", before, after)
			}
			// Git would do it.
			if name == "copy" {
				git(t, c.Dir, "cat-file", "-e", tree)
			}
		})
	}
}
