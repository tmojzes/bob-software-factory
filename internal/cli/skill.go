package cli

import (
	"context"
	_ "embed"
	"os"
	"path/filepath"
)

// skillText is the SKILL.md that teaches a Bob session the factory.
//
//go:embed skill.md
var skillText string

// skill writes the SKILL.md into the user's home, where Bob loads skills
// from. It touches nothing of the repo the user is in.
func (a *app) skill(ctx context.Context, _ []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(home, ".bob", "skills", "factory")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, "SKILL.md")
	if err := writeNew(path, skillText, 0o600); err != nil {
		return err
	}
	a.stdout.printf("wrote %s\nBob loads the skill in its next task. spec and run need BOB_API_KEY in Bob's environment: start Bob with the key exported.\n", path)
	return nil
}
