package hook

import "github.com/msidorkevich/mill/internal/config"

// MissingEnv returns the hook_env names that getenv reports unset or empty, in config
// order. It returns nil when neither on_publish nor on_update is configured, since then
// no hook ever reads them.
func MissingEnv(cfg config.Config, getenv func(string) string) []string {
	if cfg.OnPublish == "" && cfg.OnUpdate == "" {
		return nil
	}
	var missing []string
	for _, name := range cfg.HookEnv {
		if getenv(name) == "" {
			missing = append(missing, name)
		}
	}
	return missing
}
