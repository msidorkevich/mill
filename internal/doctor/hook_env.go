package doctor

import (
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/hook"
)

// checkHookEnv reports the hook_env variables that are not set in this shell. A hook run
// from mill tui inherits the shell that started mill, so an unset variable fails the hook
// there even when the repository's config names it.
func checkHookEnv(opts Options, cfg config.Config) Check {
	c := Check{Name: "hook_env"}
	if missing := hook.MissingEnv(cfg, opts.Getenv); len(missing) > 0 {
		c.Status = Fail
		c.Detail = fmt.Sprintf("hook_env names %s, which is not set in this shell; export it before running mill (and restart mill tui from a shell where it is set), or remove it from hook_env in .mill/config.toml", strings.Join(missing, ", "))
		return c
	}
	c.Status = OK
	if len(cfg.HookEnv) == 0 {
		c.Detail = "hook_env is empty"
	} else {
		c.Detail = fmt.Sprintf("hook_env: %d variable(s) set", len(cfg.HookEnv))
	}
	return c
}
