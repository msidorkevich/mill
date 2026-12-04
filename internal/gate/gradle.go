package gate

import (
	"strconv"
	"strings"
	"time"
)

// GradleDaemonIdleTimeout is how long a Gradle daemon started by a gate command stays alive
// with no build to run. Gradle's own default is three hours.
const GradleDaemonIdleTimeout = 60 * time.Second

// gradleIdleTimeoutOpt is the JVM option that sets GradleDaemonIdleTimeout.
var gradleIdleTimeoutOpt = "-Dorg.gradle.daemon.idletimeout=" + strconv.FormatInt(GradleDaemonIdleTimeout.Milliseconds(), 10)

// withGradleIdleTimeout returns a copy of env whose GRADLE_OPTS ends with the daemon idle
// timeout option, after any value GRADLE_OPTS already had. env itself is never modified.
//
// Verified with Gradle 9.9.3 (SDKMAN, JAVA_HOME=~/.sdkman/candidates/java/current) on a
// scratch project in a temporary directory with its own GRADLE_USER_HOME:
// GRADLE_OPTS="-Xmx64m -Dorg.gradle.daemon.idletimeout=15000" gradle hello started a daemon
// whose log (GRADLE_USER_HOME/daemon/9.9.3/daemon-<pid>.out.log) shows
// "DefaultDaemonContext[...,idleTimeout=15000,...]", and the daemon process exited by itself
// about 15 s after the build finished. The client reads -D options from GRADLE_OPTS as
// system properties and passes the idle timeout to the daemon it starts, so no
// gradle.properties file is needed in the worktree. A -D given later in GRADLE_OPTS wins,
// so appending overrides an idle timeout the operator set there.
//
// The leftover reaper: the daemon is spawned by the gate command's Gradle client and
// inherits its environment, including host.AttemptEnv (`ps eww` on the daemon showed
// MILL_ATTEMPT=<marker> and the GRADLE_OPTS above). So reapLeftovers finds a daemon the gate
// started by its marker once the command exits, sends it SIGTERM (SIGKILL after the grace)
// and records it under Leftover. The short idle timeout is the backstop for a daemon the
// reaper missed (e.g. when it could not list processes). A daemon that already ran before
// the gate (started without the gate's marker) and that the command merely reused is not
// the gate's, and the reaper leaves it alone. The gate never runs `gradle --stop`: that
// would stop every daemon of the user's Gradle version, including other agents' builds.
func withGradleIdleTimeout(env []string) []string {
	opts := ""
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "GRADLE_OPTS="); ok {
			opts = v
			continue
		}
		out = append(out, kv)
	}
	if strings.TrimSpace(opts) == "" {
		opts = gradleIdleTimeoutOpt
	} else {
		opts += " " + gradleIdleTimeoutOpt
	}
	return append(out, "GRADLE_OPTS="+opts)
}
