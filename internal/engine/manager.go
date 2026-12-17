package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/decide"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/prompt"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// decideAttempts is how many replies the manager may give for a decision:
// the first and one more, which is told what was wrong with the first.
const decideAttempts = 2

// errNoDecision means that the manager twice replied with something that is
// not a usable decision.
var errNoDecision = errors.New("the manager gave no usable decision")

// decide returns the manager's decision of a kind for the job's pass, and for
// head, the commit that it is to judge, or "" if it judges none. A decision
// that was saved before is returned as it is, without asking: the run that
// saved it may have been stopped before it acted on it. Otherwise the manager
// is asked in a read-only step in dir, with the prompt that ask builds. For a
// next decision, ask is called after the owner's steering notes are taken into
// the job (see takeSteer), and they are removed once the decision is saved.
// parse reads its final message, and a reply that it refuses is asked again
// once, with the reason. The decision is appended to the job's decision log
// before it is returned, as parse gave it.
//
// Two replies that parse refuses are errNoDecision, with the reason.
func (e *Engine) decide(ctx context.Context, h *job.Handle, cfg config.Config, kind, head, dir string, ask func() string, parse func(string) (any, error)) (json.RawMessage, error) {
	j := &h.Job
	log := e.path(j.ID, decisionsFile)
	if saved, ok, err := decide.LastAt(log, j.Pass, kind, head); err != nil || ok {
		return saved, err
	}
	passDir := e.Store.PassDir(j.ID, j.Pass)
	if err := os.MkdirAll(passDir, 0o700); err != nil {
		return nil, err
	}
	steered := kind == kindNext
	if steered {
		// Saved before the manager is asked, so that a stop cannot lose them.
		if err := e.takeSteer(h); err != nil {
			return nil, err
		}
	}
	text := ask()
	var failed error
	problem := ""
	for range decideAttempts {
		asked := text
		if problem != "" {
			asked = prompt.ManagerAgain(text, problem)
		}
		res, err := e.runStep(ctx, h, e.primed(*j, runtime.Request{
			Agent:          runtime.Manager,
			Model:          cfg.Models.Manager,
			Dir:            dir,
			Prompt:         asked,
			TranscriptPath: filepath.Join(passDir, decide.TranscriptName(kind, head)+".jsonl"),
			ReadOnly:       true,
		}), cfg)
		if errors.Is(err, runtime.ErrFailed) {
			failed = err
			continue
		}
		if err != nil {
			return nil, afterFailure(err, failed)
		}
		decision, err := parse(res.Final)
		if err != nil {
			problem = err.Error()
			failed = fmt.Errorf("%w for %s: %w", errNoDecision, kind, err)
			continue
		}
		raw, err := json.Marshal(decision)
		if err != nil {
			return nil, err
		}
		record := decide.Record{Time: time.Now().UTC(), Pass: j.Pass, Kind: kind, Head: head, Decision: raw}
		if err := decide.Append(log, record); err != nil {
			return nil, err
		}
		if steered {
			// The manager has read them, and the decision is saved.
			if err := e.dropSteer(h); err != nil {
				return nil, err
			}
		}
		return raw, nil
	}
	return nil, failed
}
