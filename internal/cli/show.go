package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/tmojzes/bob-software-factory/internal/check"
	"github.com/tmojzes/bob-software-factory/internal/decide"
	"github.com/tmojzes/bob-software-factory/internal/engine"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
)

// maxShown is how many bytes of a file are shown: its end, if it has more.
const maxShown = 64 << 10

func (a *app) show(ctx context.Context, args []string) error {
	return a.onJob(ctx, "show", args[0], func(e *engine.Engine, id int) error {
		j, err := e.Store.Get(id)
		if err != nil {
			return fmt.Errorf("job %d: %w", id, err)
		}
		dir := e.Store.Dir(id)
		if _, err := os.Stat(filepath.Join(dir, "plan.md")); errors.Is(err, fs.ErrNotExist) {
			a.stdout.printf("job %d has no plan yet: `factory plan` writes it. The feature is:\n\n%s\n\n", id, j.Feature)
		}
		files, err := readable(dir)
		if err != nil {
			return fmt.Errorf("job %d: %w", id, err)
		}
		for _, path := range files {
			intro := ""
			if path == filepath.Join(dir, "plan.md") {
				intro = gatesTable(dir, j)
			}
			if err := a.print(path, intro); err != nil {
				return fmt.Errorf("job %d: %w", id, err)
			}
		}
		stage := string(j.Stage)
		if j.Stage == job.Working {
			stage += ", " + string(j.Phase)
		}
		var others []job.Job
		if j.After != 0 {
			other, err := e.Store.Get(j.After)
			switch {
			case err == nil:
				others = append(others, other)
			case !errors.Is(err, job.ErrNotFound):
				return fmt.Errorf("job %d: %w", j.After, err)
			}
		}
		after, needs := engine.Waits(j, others)
		if after != 0 {
			stage += fmt.Sprintf(" (after job %d)", after)
		}
		a.stdout.printf("job %d (%s): %s, pass %d, cost %d tokens\n", id, job.Title(j.Feature), stage, j.Pass, j.Cost)
		if needs != "" {
			a.stdout.printf("needs you: %s without `--after`\n", needs)
		}
		if len(j.Pieces) > 0 {
			a.stdout.printf("workers of pass %d:\n", j.PiecesPass)
			for _, p := range j.Pieces {
				first, _, _ := strings.Cut(strings.TrimSpace(p.Instruction), "\n")
				a.stdout.printf("- worker %d (%s): %d tokens, %s\n", p.K, plainLine(p.State), p.Tokens, plainLine(first))
			}
		}
		if j.PRURL != "" {
			a.stdout.printf("PR: %s\n", j.PRURL)
		}
		if len(j.Notes) > 0 {
			a.stdout.printf("notes the job reads next:\n")
			for _, note := range j.Notes {
				a.stdout.printf("- %s\n", plainLine(note))
			}
		}
		a.printDecisions(dir, j)
		a.stdout.printf("all files: %s\n", dir)
		// The job was shown, so not being able to name the config is no failure.
		if name, err := e.ConfigName(ctx); err != nil {
			a.stdout.printf("config: unknown (%s)\n", clip(oneLine(err.Error()), maxCause))
		} else {
			a.stdout.printf("config: %s\n", name)
		}
		return nil
	})
}

// printDecisions tells where the manager's decisions are, and what the last
// one was. For a job that waits in plan-ready because the manager changed the
// plan, it says why. A job with no decisions has nothing to tell.
func (a *app) printDecisions(dir string, j job.Job) {
	path := filepath.Join(dir, "decisions.jsonl")
	records, err := decide.Read(path)
	if err != nil {
		// The job is shown all the same: this is when the owner looks.
		a.stdout.printf("decisions: %s (cannot be read: %s)\n", path, clip(oneLine(err.Error()), maxCause))
		return
	}
	if len(records) == 0 {
		return
	}
	last := records[len(records)-1]
	a.stdout.printf("decisions: %s\n", path)
	a.stdout.printf("last decision: %s of pass %d: %s\n", last.Kind, last.Pass, plainLine(last.Summary()))
	if reason := decide.LastReplan(records); reason != "" && j.Stage == job.PlanReady {
		a.stdout.printf("%s\n", engine.ManagerChanged(plainLine(reason)))
	}
}

// gatesTable tells, for each gate of the job's plan in dir, how it is on the
// base commit that the plan's states are of, what the plan chose for it, and
// how it did in the newest pass that ran the gates. Before approval, it says
// that the choices are the planner's proposal. It is "" if the plan cannot be
// read.
func gatesTable(dir string, j job.Job) string {
	data, err := os.ReadFile(filepath.Join(dir, "plan.md"))
	if err != nil {
		return ""
	}
	p, err := plan.Parse(string(data))
	if err != nil {
		return ""
	}
	atBase := "at base"
	if j.GatesBase != "" {
		atBase = fmt.Sprintf("at base (%.12s)", j.GatesBase)
	}
	last := lastRun(dir)
	rows := [][]string{{"gate", atBase, "choice", "last run"}}
	for _, g := range p.Gates {
		state, choice, run := "green", "must pass", "-"
		if g.RedAtBase {
			state = "red"
		}
		switch {
		case g.MustPass:
		case g.Reason != "":
			choice = "not this task: " + g.Reason
		default:
			choice = "none yet"
		}
		if passed, ran := last[g.Command]; ran && passed {
			run = "passed"
		} else if ran {
			run = "failed"
		}
		rows = append(rows, []string{"`" + plainLine(g.Command) + "`", state, plainLine(choice), run})
	}
	table := columns(rows, " | ")
	if j.Stage == job.PlanReady && slices.ContainsFunc(p.Gates, func(g plan.Gate) bool { return g.RedAtBase }) {
		table += "the planner proposed these choices; change them in plan.md before approving\n"
	}
	return table
}

// lastRun tells, by command, whether each gate passed in the newest pass
// that ran the gates. It is empty if none did, or that pass's results
// cannot be read.
func lastRun(dir string) map[string]bool {
	passes, err := list(filepath.Join(dir, "passes"), "*")
	if err != nil {
		return nil
	}
	for _, pass := range slices.Backward(passes) {
		data, err := os.ReadFile(filepath.Join(pass, "gates", "checks.json"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		var outcomes []check.Outcome
		if err != nil || json.Unmarshal(data, &outcomes) != nil {
			return nil
		}
		passed := map[string]bool{}
		for _, o := range outcomes {
			passed[o.Command] = o.Passed()
		}
		return passed
	}
	return nil
}

// columns lines up the cells of rows, with sep between them.
func columns(rows [][]string, sep string) string {
	var widths []int
	for _, row := range rows {
		for i, cell := range row {
			if i == len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], utf8.RuneCountInString(cell))
		}
	}
	var b strings.Builder
	for _, row := range rows {
		cells := make([]string, len(row))
		for i, cell := range row {
			cells[i] = cell + strings.Repeat(" ", widths[i]-utf8.RuneCountInString(cell))
		}
		b.WriteString(strings.TrimRight(strings.Join(cells, sep), " ") + "\n")
	}
	return b.String()
}

// readable are the files of a job that are made to be read: the plan, the
// one before the manager changed it, why it is stuck, and then by pass what
// the workers said, what was found, what the integrity check found, the gates
// and the reviews. The logs of Bob are not.
func readable(dir string) ([]string, error) {
	files := []string{filepath.Join(dir, "plan.md"), filepath.Join(dir, "plan.previous.md"), filepath.Join(dir, "stuck.md")}
	passes, err := list(filepath.Join(dir, "passes"), "*")
	if err != nil {
		return nil, err
	}
	for _, pass := range passes {
		workers, err := list(pass, "worker-*.md")
		if err != nil {
			return nil, err
		}
		files = append(files, workers...)
		files = append(files, filepath.Join(pass, "findings.md"), filepath.Join(pass, "integrity.md"), filepath.Join(pass, "gates", "checks.json"))
		for _, in := range [][2]string{{filepath.Join(pass, "gates"), "*.log"}, {pass, "review-*.md"}} {
			found, err := list(in[0], in[1])
			if err != nil {
				return nil, err
			}
			files = append(files, found...)
		}
	}
	return files, nil
}

// list returns what is in a directory under names that match, so that 10
// comes after 9. The directory may not be there.
func list(dir, pattern string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if ok, _ := filepath.Match(pattern, e.Name()); ok {
			names = append(names, e.Name())
		}
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(len(digits(a))-len(digits(b)), strings.Compare(digits(a), digits(b)), strings.Compare(a, b))
	})
	for i, name := range names {
		names[i] = filepath.Join(dir, name)
	}
	return names, nil
}

// digits is the number that a name starts with, as text.
func digits(name string) string {
	return name[:len(name)-len(strings.TrimLeft(name, "0123456789"))]
}

// print prints a file under its path, if there is such a file, with intro
// between them.
func (a *app) print(path, intro string) error {
	// Opening a pipe would wait for who writes to it.
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
		return nil
	}
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // removed just now
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if info, err = f.Stat(); err != nil {
		return err
	}
	start := max(0, info.Size()-maxShown)
	text, err := io.ReadAll(io.NewSectionReader(f, start, info.Size()-start))
	if err != nil {
		return err
	}
	a.stdout.printf("==> %s\n", path)
	if start > 0 {
		text = fromLineStart(text)
		a.stdout.printf("(only the end: the last %d of %d bytes. All of it is in %s)\n", len(text), info.Size(), path)
	}
	if intro != "" {
		a.stdout.printf("\n%s", intro)
	}
	a.stdout.printf("\n%s\n\n", bytes.TrimRight(text, "\n"))
	return nil
}

// fromLineStart is what remains of the end of a file without its first line,
// which may be cut off, or without part of a character if there is no other.
func fromLineStart(text []byte) []byte {
	if _, rest, _ := bytes.Cut(text, []byte("\n")); len(bytes.TrimSpace(rest)) > 0 {
		return rest
	}
	for len(text) > 0 && !utf8.RuneStart(text[0]) {
		text = text[1:]
	}
	return text
}
