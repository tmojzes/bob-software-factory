package cli

import (
	"context"
	"slices"
)

// publish opens the PR of each job that is ready, in the order given, and goes
// on with the others if one of them fails.
func (a *app) publish(ctx context.Context, args []string) error {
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
		err := e.Publish(ctx, id)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			a.complain(withNext(e.Store, id, "publish", err))
			failed = errSaid
		}
	}
	return failed
}
