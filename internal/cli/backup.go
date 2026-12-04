package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// runBackup copies the project database to .mill/backups and prints the copy's path.
func runBackup(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "backup")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	paths, _, s, err := openProject(ctx, env)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill backup: %v\n", err)
		return ExitError
	}
	defer s.Close()
	dst, err := s.Backup(ctx, filepath.Join(paths.MillDir, "backups"), store.BackupName("manual", time.Now()))
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill backup: %v\nFix the .mill/backups directory or free disk space, then run mill backup again.\n", err)
		return ExitError
	}
	fmt.Fprintln(env.Stdout, dst)
	return ExitOK
}
