// Package cli is the command line of the factory.
package cli

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/engine"
	"github.com/tmojzes/bob-software-factory/internal/forge"
	"github.com/tmojzes/bob-software-factory/internal/gateway"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/proc"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
	"github.com/tmojzes/bob-software-factory/internal/tui"
)

// The exit codes.
const (
	exitOK     = 0
	exitError  = 1
	exitUsage  = 2
	exitHalted = 3
)

// maxCause is how many characters of the reason of a halt are shown. The logs
// of the job have the rest.
const maxCause = 500

var (
	// errNoKey means that a command that starts Bob has no key to give it.
	errNoKey = errors.New("no key")
	// errSaid means that what is wrong has been said already.
	errSaid = errors.New("said already")
)

// usageError is what is wrong with the arguments.
type usageError string

func (e usageError) Error() string { return string(e) }

// command is one of the program's commands.
type command struct {
	name, args, help string
	// takes is the least and the most arguments it has. The most is negative
	// if there is no limit.
	takes [2]int
	run   func(a *app, ctx context.Context, args []string) error
	// stopped is what to say if it was cancelled, if not the usual.
	stopped string
	// local means that it takes --local and --profile.
	local bool
	// takesModel means that it takes --model.
	takesModel bool
	// takesAfter means that it takes --after.
	takesAfter bool
}

var commands = []command{
	{name: "init", args: "[--local] [--model ID] [--profile P]", help: "write a starter .factory.yml (or with --local one outside the repo); a model reads the repo and proposes the gates; ID is the model of every agent role; P is bob or litellm", run: (*app).init, stopped: "stopped: no .factory.yml was written", local: true, takesModel: true},
	{name: "skill", help: "install the Bob skill that drives the factory", run: (*app).skill, stopped: "stopped: no SKILL.md was written"},
	{name: "add", args: `[--after <id>] "<feature>"`, help: "queue a feature; with --after, it is planned once job <id> is merged", takes: [2]int{1, 1}, run: (*app).add, stopped: "stopped: nothing was added", takesAfter: true},
	{name: "plan", help: "write plans for every queued job", run: (*app).plan},
	{name: "show", args: "<id>", help: "print the job's files, plan first", takes: [2]int{1, 1}, run: (*app).show},
	{name: "approve", args: "<id>...", help: "approve plans", takes: [2]int{1, -1}, run: (*app).approve},
	{name: "reject", args: `<id> "<why>"`, help: "back to queued; next `plan` run uses the reason", takes: [2]int{2, 2}, run: (*app).reject},
	{name: "run", help: "work through approved jobs, oldest first", run: (*app).run},
	{name: "tui", help: "watch the jobs live, and run them there", run: (*app).tui, stopped: "stopped: the tui closed, and the jobs stay where they are"},
	{name: "publish", args: "<id>...", help: "open the PRs of ready jobs", takes: [2]int{1, -1}, run: (*app).publish},
	{name: "rework", args: `<id> ["note"]`, help: "queue a ready, pr-open or stuck job for another pass", takes: [2]int{1, 2}, run: (*app).rework},
	{name: "status", help: "table of jobs; also settles merged/closed PRs", run: (*app).status},
	{name: "drop", args: "<id>", help: "abandon a job and delete its checkout", takes: [2]int{1, 1}, run: (*app).drop},
}

func (c command) usage() string {
	return strings.TrimSpace("factory " + c.name + " " + c.args)
}

// usage is the help for all commands.
func usage() string {
	var b strings.Builder
	b.WriteString("usage: factory <command>\n\n")
	width := 0
	for _, c := range commands {
		width = max(width, len(c.usage()))
	}
	for _, c := range commands {
		fmt.Fprintf(&b, "  %-*s %s\n", width, c.usage(), c.help)
	}
	b.WriteString("\nExit codes: 0 success, 1 error, 2 wrong arguments, 3 nothing can go on until you fix something.\n")
	return b.String()
}

// app is one run of the program.
type app struct {
	stdout, stderr *cleaner
	// local is --local, profile --profile, model --model, and after --after,
	// or 0.
	local   bool
	profile string
	model   string
	after   int
	// stopped is what to say if the command was cancelled, if it knows better
	// than its entry in commands.
	stopped string
}

// Main runs the command that the arguments name and returns the exit code. A
// command that ends because ctx does leaves every job as it is.
func Main(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	a := &app{stdout: &cleaner{w: stdout}, stderr: &cleaner{w: stderr}}
	if len(args) == 0 {
		a.stderr.printf("%s", usage())
		return exitUsage
	}
	if slices.Contains([]string{"help", "-h", "-help", "--help"}, args[0]) {
		a.stdout.printf("%s", usage())
		return exitOK
	}
	i := slices.IndexFunc(commands, func(c command) bool { return c.name == args[0] })
	if i < 0 {
		a.stderr.printf("factory: there is no command %q\n%s", args[0], usage())
		return exitUsage
	}
	c := commands[i]
	rest, err := c.parse(args[1:], a)
	if err == nil {
		err = c.run(a, ctx, rest)
	}
	if err == nil {
		err = a.stdout.err
	}
	return a.exit(ctx, c, err)
}

// parse returns the arguments of a command. Its only flags, but for help, are
// --local, --profile and --model, if it takes those.
func (c command) parse(args []string, a *app) ([]string, error) {
	flags := flag.NewFlagSet(c.name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	if c.local {
		flags.BoolVar(&a.local, "local", false, "")
		flags.StringVar(&a.profile, "profile", "bob", "")
	}
	if c.takesModel {
		flags.StringVar(&a.model, "model", "", "")
	}
	after := ""
	if c.takesAfter {
		flags.StringVar(&after, "after", "", "")
	}
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil, err
	} else if err != nil {
		return nil, usageError(err.Error() + "; put -- before text that starts with -")
	}
	args = flags.Args()
	var err error
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "after" {
			if a.after, err = parseID(after); err != nil {
				err = usageError("--after: " + err.Error())
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if _, known := gateway.ProfileByName(a.profile); c.local && !known {
		return nil, usageError(fmt.Sprintf("--profile %q is not one the factory knows: use bob or litellm", a.profile))
	}
	switch least, most := c.takes[0], c.takes[1]; {
	case len(args) < least:
		return nil, usageError("something is missing")
	case most >= 0 && len(args) > most:
		return nil, usageError("these are too many arguments; put text in quotes")
	}
	return args, nil
}

// exit says how the command ended, and returns the exit code for it.
func (a *app) exit(ctx context.Context, c command, err error) int {
	wrong := usageError("")
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, flag.ErrHelp):
		a.stdout.printf("usage: %s\n\n%s\n", c.usage(), c.help)
		return exitOK
	case errors.As(err, &wrong):
		a.stderr.printf("factory %s: %s\nusage: %s\n", c.name, wrong, c.usage())
		return exitUsage
	case ctx.Err() != nil:
		said := cmp.Or(a.stopped, c.stopped)
		if said == "" {
			said = fmt.Sprintf("stopped: the job stays where it is, and `factory %s` goes on from there", c.name)
		}
		a.complain(errors.New(said))
	case errors.Is(err, errNoKey):
		a.complain(fmt.Errorf("%s is not set: it is the key for the gateway. Set it in the environment, then use `factory %s` again", proc.KeyVariable, c.name))
		return exitHalted
	case errors.Is(err, engine.ErrHalted):
		a.complain(halted(err))
		return exitHalted
	case !errors.Is(err, errSaid):
		a.complain(err)
	}
	return exitError
}

// complain says what is wrong, on one line.
func (a *app) complain(err error) { a.stderr.printf("factory: %s\n", oneLine(err.Error())) }

// halted is a halt of the engine, whose last line is what to do.
func halted(err error) error {
	text := err.Error()
	if i := strings.LastIndex(text, "\n"); i >= 0 {
		return fmt.Errorf("%s; %s", clip(oneLine(text[:i]), maxCause), text[i+1:])
	}
	return err
}

// open returns the engine for the repo that the program was started in. It
// says what it does on out.
func (a *app) open(ctx context.Context, out io.Writer) (*engine.Engine, error) {
	owner, err := here(ctx)
	if err != nil {
		return nil, err
	}
	id, err := owner.RepoID(ctx)
	if err != nil {
		return nil, err
	}
	root, err := stateRoot()
	if err != nil {
		return nil, err
	}
	store, err := job.Open(root, id)
	if err != nil {
		return nil, err
	}
	local, err := localConfigDir(id)
	if err != nil {
		return nil, err
	}
	// The owner's repo has one writer at a time, also across processes.
	owner.Lock = func(ctx context.Context) (func(), error) { return store.LockContext(ctx, "owner-repo") }
	return &engine.Engine{Store: store, Owner: owner, Forge: forge.GH{}, LocalConfig: local, Out: out}, nil
}

// here is the checkout that the program was started in.
func here(ctx context.Context) (gitx.Owner, error) {
	dir, err := os.Getwd()
	if err != nil {
		return gitx.Owner{}, err
	}
	return gitx.Find(ctx, dir)
}

// stateRoot is where the jobs of all repos are.
func stateRoot() (string, error) {
	// A relative one is to be ignored, says the XDG specification.
	if dir := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "factory"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "factory"), nil
}

// localConfigDir is where the owner's own config for a repo is, if there is
// one: the repo's is not read then.
func localConfigDir(repoID string) (string, error) {
	if dir := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "factory", repoID), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "factory", repoID), nil
}

// useGateway builds the runner that the engine's steps use, from the gateway
// in the config that the jobs use now and the key in the environment. The key
// is read here, held in the runner, and never printed or given to a child.
func (a *app) useGateway(ctx context.Context, e *engine.Engine) error {
	_, err := a.gateway(ctx, e)
	return err
}

// gateway is useGateway, also returning the config it read, for a command
// that shows it.
func (a *app) gateway(ctx context.Context, e *engine.Engine) (config.Config, error) {
	cfg, err := e.Config(ctx)
	if err != nil {
		return config.Config{}, err
	}
	runner, err := newRunner(cfg.Gateway)
	if err != nil {
		return config.Config{}, err
	}
	e.Runner = runner
	return cfg, nil
}

// newRunner is the runner of a gateway that a config has resolved, with the
// key in the environment.
func newRunner(g config.Gateway) (*runtime.Runner, error) {
	p, ok := gateway.ProfileByName(g.Profile)
	if !ok {
		return nil, fmt.Errorf("gateway.profile: %q is not one the factory knows", g.Profile)
	}
	p.Base = g.Base
	if g.UserAgent != "" {
		p.UserAgent = g.UserAgent
	}
	return runtime.NewRunner(p, os.Getenv(proc.KeyVariable)), nil
}

// stepError is the error of a step that failed, with what to do about it
// before the command is used again.
func stepError(err error, command string) error {
	todo := "fix that"
	if errors.Is(err, runtime.ErrUnavailable) {
		todo = "check " + proc.KeyVariable + ", the credit for the gateway and the network"
	}
	return fmt.Errorf("%s; %s, then use `factory %s` again", clip(oneLine(err.Error()), maxCause), todo, command)
}

// checkKey is for the commands that start the agents. It comes before all
// else.
func checkKey() error {
	if strings.TrimSpace(os.Getenv(proc.KeyVariable)) == "" {
		return errNoKey
	}
	return nil
}

// parseID reads the ID of a job.
func parseID(s string) (int, error) {
	id, err := strconv.Atoi(s)
	if err != nil || id < 1 || strconv.Itoa(id) != s {
		return 0, usageError(fmt.Sprintf("%q is not the ID of a job", s))
	}
	return id, nil
}

func (a *app) add(ctx context.Context, args []string) error {
	feature := args[0]
	if strings.TrimSpace(feature) == "" {
		return usageError("say what the feature is")
	}
	e, err := a.open(ctx, a.stdout)
	if err != nil {
		return err
	}
	waits := false
	if a.after != 0 {
		other, err := e.Store.Get(a.after)
		if errors.Is(err, job.ErrNotFound) {
			return fmt.Errorf("there is no job %d, so nothing was queued: `factory status` lists the jobs", a.after)
		}
		if err != nil {
			return err
		}
		if other.Stage == job.Dropped || other.Stage == job.Closed {
			return fmt.Errorf("job %d was %s, so it will never be merged, and nothing was queued", a.after, other.Stage)
		}
		waits = other.Stage != job.Done
	}
	j, err := e.Store.AddAfter(feature, a.after)
	if err != nil {
		return err
	}
	if waits {
		a.stdout.printf("job %d: queued: %s. `factory plan` writes its plan once job %d is merged\n", j.ID, job.Title(feature), a.after)
		return nil
	}
	a.stdout.printf("job %d: queued: %s. `factory plan` writes its plan\n", j.ID, job.Title(feature))
	return nil
}

func (a *app) plan(ctx context.Context, _ []string) error {
	if err := checkKey(); err != nil {
		return err
	}
	e, err := a.open(ctx, a.stdout)
	if err != nil {
		return err
	}
	if err := a.useGateway(ctx, e); err != nil {
		return err
	}
	err = e.WritePlans(ctx)
	if err == nil && !a.stdout.used {
		a.stdout.printf("nothing to do: no job waits for its plan, see `factory status`\n")
	}
	if err == nil {
		return nil
	}
	return stepError(err, "plan")
}

func (a *app) approve(ctx context.Context, args []string) error {
	var ids []int
	for _, arg := range args {
		id, err := parseID(arg)
		if err != nil {
			return err
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	e, err := a.open(ctx, a.stdout)
	if err != nil {
		return err
	}
	var failed error
	for _, id := range ids {
		err := e.Approve(ctx, id)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			a.complain(withNext(e.Store, id, "approve", err))
			failed = errSaid
		}
	}
	return failed
}

// onJob runs a command that is about one job.
func (a *app) onJob(ctx context.Context, name, arg string, do func(e *engine.Engine, id int) error) error {
	id, err := parseID(arg)
	if err != nil {
		return err
	}
	e, err := a.open(ctx, a.stdout)
	if err != nil {
		return err
	}
	if err := do(e, id); err != nil {
		return withNext(e.Store, id, name, err)
	}
	return nil
}

func (a *app) reject(ctx context.Context, args []string) error {
	if strings.TrimSpace(args[1]) == "" {
		return usageError("say why: the next plan is written from that")
	}
	return a.onJob(ctx, "reject", args[0], func(e *engine.Engine, id int) error { return e.Reject(ctx, id, args[1]) })
}

func (a *app) rework(ctx context.Context, args []string) error {
	note := ""
	if len(args) > 1 {
		note = args[1]
	}
	return a.onJob(ctx, "rework", args[0], func(e *engine.Engine, id int) error { return e.Rework(ctx, id, note) })
}

func (a *app) drop(ctx context.Context, args []string) error {
	return a.onJob(ctx, "drop", args[0], func(e *engine.Engine, id int) error { return e.Drop(ctx, id) })
}

// usableIn are the stages in which the commands about a job can be used.
var usableIn = map[string][]job.Stage{
	"approve": {job.PlanReady, job.Approved, job.Stuck, job.PROpen},
	"reject":  {job.PlanReady},
	"rework":  {job.Stuck, job.Ready, job.PROpen},
	"publish": {job.Ready},
}

// withNext adds to the error of a command about a job which command can be
// used next, unless the error names one.
func withNext(store *job.Store, id int, name string, err error) error {
	if errors.Is(err, job.ErrNotFound) {
		return fmt.Errorf("job %d: there is no such job: `factory status` lists them", id)
	}
	if errors.Is(err, job.ErrBusy) {
		return fmt.Errorf("%w: try again later, `factory status` shows where it is", err)
	}
	if strings.Contains(err.Error(), "`factory ") {
		return err
	}
	j, getErr := store.Get(id)
	if getErr != nil {
		return err
	}
	if slices.Contains(usableIn[name], j.Stage) || name == "drop" && j.Stage != job.Done {
		return fmt.Errorf("%w: fix that, then use `factory %s %d` again", err, name, id)
	}
	return fmt.Errorf("%w: %s", err, nextFor(j))
}

// nextFor is the command with which a job goes on.
func nextFor(j job.Job) string {
	switch j.Stage {
	case job.Queued, job.Planning:
		return "`factory plan` writes its plan"
	case job.PlanReady:
		return fmt.Sprintf("`factory approve %d` is next", j.ID)
	case job.Ready:
		return fmt.Sprintf("`factory publish %d` opens its PR", j.ID)
	case job.Stuck, job.PROpen:
		return fmt.Sprintf("`factory rework %d` is next", j.ID)
	case job.Done, job.Closed, job.Dropped:
		return "`factory add` queues another"
	}
	return "`factory run` works on it"
}

func (a *app) run(ctx context.Context, _ []string) error {
	if err := checkKey(); err != nil {
		return err
	}
	e, err := a.open(ctx, a.stdout)
	if err != nil {
		return err
	}
	if err := a.useGateway(ctx, e); err != nil {
		return err
	}
	if err := e.Run(ctx); err != nil {
		return err
	}
	if !a.stdout.used {
		a.stdout.printf("nothing to do: no job is approved or to be reworked, see `factory status`\n")
	}
	return nil
}

// tui watches the jobs in the terminal, with the engine embedded so that the
// owner can start and stop a run there.
func (a *app) tui(ctx context.Context, _ []string) error {
	if err := checkKey(); err != nil {
		return err
	}
	e, err := a.open(ctx, a.stdout)
	if err != nil {
		return err
	}
	cfg, err := a.gateway(ctx, e)
	if err != nil {
		return err
	}
	return tui.Run(ctx, e, cfg)
}

// status prints the table also if it could not be brought up to date.
func (a *app) status(ctx context.Context, _ []string) error {
	// Only the table goes to standard output.
	e, err := a.open(ctx, a.stderr)
	if err != nil {
		return err
	}
	settleErr := e.Settle(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	rows, err := e.Rows(ctx)
	switch {
	case len(rows) > 0:
		a.stdout.printf("%s", table(rows))
	case err == nil:
		a.stdout.printf("no jobs yet: `factory add \"<feature>\"` queues one\n")
	}
	return firstOf(err, settleErr)
}

// firstOf is the first error. Settle and Rows tend to fail for the same reason.
func firstOf(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// table is the table of jobs.
func table(rows []engine.Row) string {
	cells := [][]string{{"ID", "FEATURE", "STAGE", "PASS", "COST", "NEEDS YOU"}}
	var notes []string
	for _, r := range rows {
		pass := "-"
		if r.Pass > 0 {
			pass = strconv.Itoa(r.Pass)
		}
		cells = append(cells, []string{strconv.Itoa(r.ID), plainLine(r.Feature), r.StageText(), pass, strconv.FormatInt(r.Cost, 10), r.NeedsYou})
		if len(r.Red) > 0 {
			gates := make([]string, len(r.Red))
			for i, g := range r.Red {
				gates[i] = "`" + plainLine(g) + "`"
			}
			notes = append(notes, fmt.Sprintf("job %d: red after the last verify: %s", r.ID, strings.Join(gates, ", ")))
		}
		if r.Replan != "" {
			notes = append(notes, fmt.Sprintf("job %d: %s", r.ID, engine.ManagerChanged(plainLine(r.Replan))))
		}
	}
	var b strings.Builder
	for _, row := range cells {
		line := ""
		for i, cell := range row {
			width := 0
			for _, other := range cells {
				width = max(width, utf8.RuneCountInString(other[i]))
			}
			line += cell + strings.Repeat(" ", width-utf8.RuneCountInString(cell)+2)
		}
		b.WriteString(strings.TrimRight(line, " ") + "\n")
	}
	for _, line := range notes {
		b.WriteString(line + "\n")
	}
	return b.String()
}
