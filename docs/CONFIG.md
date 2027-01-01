# Configuration reference

mill reads its configuration from `.mill/config.toml` in the repository root. `mill init` writes
the file with the defaults below; commit it. A key you leave out takes its default, and a key you
set replaces it (maps such as `models` and `budget.size` are replaced as a whole, not merged).

Unknown keys are errors: mill refuses to load a file that contains a key not listed here, and
names the keys, so a typo never silently falls back to a default. Every invalid value is reported
with the key to fix.

Eight keys used to be settings and are now fixed values; they are listed under
[Removed keys](#removed-keys). A file that still sets one of them to its fixed value loads with a
warning; set to any other value, it fails to load.

Durations are strings such as `"30s"`, `"20m"` or `"1h"`. Lists of strings are written as TOML
arrays. In the tables, `free-form` marks a string or path that mill does not check against a set
of values (a command, a path, a model name, a regexp or a glob; the notes say which).

## Scheduling and tasks

| Key | Default | Accepted values | What it does | When to change it |
| --- | --- | --- | --- | --- |
| `base_branch` | `"main"` (`mill init` writes the repository's own branch) | free-form branch name, not empty | Branch that tasks start from and that pull requests target. | When the repository's trunk is not `main`. |
| `remote` | `"origin"` | free-form git remote name, not empty | Remote that branches are pushed to and fetched from. | When your forge remote has another name. |
| `max_parallel` | `2` | integer >= 1 | Tasks running an agent at the same time. | Raise it on a machine and a budget that can take more agents; lower it to 1 to run tasks one by one. |
| `max_parallel_gates` | `1` | integer >= 1 | Gates running at the same time, across every mill process on the repository. | Raise it when gates are light and you have spare CPU. |
| `max_in_flight` | `max_parallel + max_parallel_gates` (3 with the defaults) | integer >= `max_parallel` | Cap on tasks started and not yet finished that hold an agent slot, plus keeper work. A task waiting for a gate slot or for the machine load holds no agent slot and does not count, so agents keep working while the gate is the bottleneck. | When you want fewer tasks started at once than the sum allows, or more when agents sit idle. |
| `max_attempts` | `3` | integer >= 1 | Implement attempts per task before it is blocked. A failing verdict whose verifier findings are all new does not count, and at most this many such attempts go uncounted per run (see [GUIDE.md](GUIDE.md)). | Raise it for flaky or hard work; lower it to stop spending sooner. |
| `gc_retention_days` | `14` | integer >= 1 | Days `mill gc` keeps the run logs (`.mill/runs/`) of landed or dropped tasks, of settled goals' plans and of old combined checks, and the stored gate results. `mill gc --older-than` overrides it for one run. | Lower it when `.mill/runs` takes too much disk; raise it to keep agent logs longer for inspection. |
| `owns_policy` | `"warn"` | `"warn"`, `"enforce"`, `"off"` | What happens to changes outside a task's `owns`: `warn` makes the verifier justify them, `enforce` turns them into a finding without running the gate, `off` ignores them. | `enforce` when tasks must stay in their files; `off` when ownership is not planned. |
| `clean_on_land` | `"all"` | `"all"`, `"local"`, `"off"` | What `mill sync` removes when a task has landed: `all` is the worktree, local branch and remote review branch, `local` is the worktree and local branch, `off` removes nothing. | `local` or `off` to keep remote review branches or worktrees for inspection. |
| `publish` | `"auto"` | `"auto"`, `"manual"` | `auto` publishes verified tasks as draft PRs at once; `manual` waits for `mill review approve`. | `manual` when a person must look at a task before it is pushed. |
| `publish_stacked` | `false` | `true`, `false` | `false` publishes a verified, approved task whose parent is published but not landed only after all its dependencies have landed, onto the base branch. `true` publishes it stacked on the parent's review branch at once (the earlier behaviour). | `true` when a repository wants early stacked reviews, so a child task can be reviewed while its parent is still in review. |
| `forge_workflow_push` | `"unknown"` (the key is absent) | `"yes"`, `"no"`, `"unknown"` | Whether the forge token can push workflow files under `.github/workflows/**`. `"yes"` says it can and `"no"` says it cannot; `"unknown"` means mill does not know. A fine-grained GitHub token needs the Workflows permission to push `.github/workflows/**`. `plan approve`, `plan show` and `doctor` warn unless the value is `"yes"`. | `"yes"` once the token has the Workflows permission, or `"no"` to record that it does not, so the warnings are about a known fact. |
| `worktree_root` | `""` (means `~/.cache/mill/worktrees`) | free-form path; a leading `~/` is expanded | Directory that holds task worktrees, outside the repository so that workers never write inside it. | When the home disk is small or you want worktrees on a faster volume. |
| `restack_gate` | `"local"` | `"local"`, `"ci"` | What gates a restacked task before it is pushed: `local` runs the gate, `ci` uses the review's checks read through the `status` hook. `ci` without a `status` hook falls back to `local`. It also applies to a published child, and to an approved verified child not yet published, that moves when its parent lands: with `ci` the child is pushed at once and its CI checks the new head, except that a verified child whose move needed conflict resolution (the resolver agent or a replayed recorded resolution) is gated locally first; with `local` the gate runs first (queued as keeper work under `mill run` and `mill keep --watch`). | `ci` when your CI is the authority and the status hook reports it. |
| `commit_message` | `""` (empty means the built-in template: the task title, then goal, acceptance criteria, gate, verdict, summary, cost and attempts) | Go `text/template` over the message fields listed in `mill init`'s config (`.Title`, `.TaskID`, `.GoalID`, `.GoalTitle`, `.Stacked`, `.Acceptance`, `.GatePassed`, `.GateSHA`, `.GateCommands`, `.Verdict`, `.Summary`, `.SummaryCut`, `.CostUSD`, `.Attempts`); must parse, name only those fields and render a non-empty first line | Template for the commit message of a published task. mill always appends the `Mill-Task`, `Mill-Goal`, `Mill-Repo` and `Mill-Base` trailers after it. | To match your repository's commit conventions or leave out lines such as the cost: `commit_message = "{{.Title}}\n\nTask: {{.TaskID}}\n{{range .Acceptance}}- {{.}}\n{{end}}"` has no cost line. |
| `pr_description` | `""` (empty means the built-in template: the default commit message without its subject line) | Go `text/template` over the same fields as `commit_message`; must parse and name only those fields | Template for the `description` in the publish hook document, which the hook uses as the pull request body. No trailers are added. The pull request title stays the task title. | To shape pull request bodies for your forge or team. |

## Gate

| Key | Default | Accepted values | What it does | When to change it |
| --- | --- | --- | --- | --- |
| `check_cmd` | `""` | free-form shell command, run with `sh -c` in the task's worktree | The project gate. Empty means every gate fails, because a gate with no checks is not a pass. | Always: set it when you set mill up, e.g. `make check`. |
| `gate_timeout` | `"20m"` | duration > 0 | Bound on each gate command. | When the gate legitimately takes longer, or you want hangs cut off sooner. |
| `gate_nice` | `10` on macOS and Linux, `0` elsewhere | integer >= 0; `0` disables | Runs gate commands under `nice -n <value>` so they yield the CPU to interactive work. | `0` when `nice` is unavailable or you want gates at full priority. |
| `gate_max_load` | unset (2 x CPU count); the `MILL_GATE_MAX_LOAD` environment variable overrides the file | number >= 0; `0` disables the check | Load average above which mill holds back a new gate command. A gate waits up to 60 minutes for the load to fall to this value; while any gate waits, the scheduler starts no agent. Read live: a change to the file applies to every gate that waits or starts after it (attempt, publish, move, keeper and combined check gates). | Lower it to protect a busy machine; `0` to run gates regardless of load. |
| `implementer_runs_check` | `false` | `true`, `false` | `true` tells implementer, fixer and resolver agents to run `check_cmd` themselves before they finish; `false` leaves `check_cmd` to the gate and agents run the task's checks and the tests of the packages they changed. | `true` when `check_cmd` is cheap and you want agents to catch failures before the gate. |
| `env_allow` | `[]` | list of environment variable names (letters, digits, underscores, not starting with a digit) | Extra environment variables passed to workers and gate commands, on top of the built-in allowlist. | When a build needs a variable such as `GOPROXY` or a token. |
| `gate_env` | `[]` | list of `NAME=VALUE` entries | Variables set for gate commands. | To set build flags only for gates, e.g. `CGO_ENABLED=0`. |
| `agent_env` | `[]` | list of `NAME=VALUE` entries | Variables set for implementer, verifier and fixer processes. | To limit agents' own builds, e.g. `GOFLAGS=-p=2`. |
| `test_reports` | `[]` | list of globs relative to the worktree; `**` matches any number of directories; no absolute paths or `..` | Report files mill reads after each gate command to find failed tests. | When your test runner writes XML or JSON reports, e.g. `**/build/test-results/**/TEST-*.xml`. |
| `build_outputs` | `[]` | list of paths relative to the worktree; no absolute paths or `..` | Paths that the owns check, gate reuse and the unchanged-worktree check ignore. Mill also removes them from the worktree after the gate (see [Role limits and worktree checks](REFERENCE.md#role-limits-and-worktree-checks)). | When a build writes into the worktree, e.g. `out/`. |
| `ignored_paths` | `[]` | list of free-form worktree paths | Worktree paths mill ignores. Cleaned from the worktree after the gate, like `build_outputs`. | When tooling leaves files that should not count as changes. |
| `spare_processes` | `[]` | list of regexps (Go RE2) of command lines, not empty | Processes a gate command may leave running, such as a build daemon: the gate neither kills nor reports them. | When a build tool keeps a daemon alive after the gate. |
| `auto_approve_flaky_fix` | `true` | `true`, `false` | When a gate finds a flaky test, mill drafts a goal to fix it. With `true`, mill approves that draft itself when all of these hold: the draft names at least one failing test (a draft that names none is never approved by itself), the goal is still a draft, the plan is unchanged since mill drafted it, every task is size `S`, and the plan's estimated maximum cost (the upper estimate `mill plan show` prints) is no more than the most one `S` task can cost under the budget limits (the upper estimate of a size `S`, medium-complexity task with no past costs). The goal gets a `flaky-fix-auto-approved` event. Any other draft, or a cost that cannot be estimated (a model without prices), waits for `mill plan approve`. | `false` to approve every flaky-fix goal yourself. |

## Toolchain

What mill knows about a toolchain is data in these keys. `mill init` fills them from the project's
profile.

| Key | Default | Accepted values | What it does | When to change it |
| --- | --- | --- | --- | --- |
| `narrow_check` | `""` | free-form shell command | Command agents run to check only what they changed. Empty means none. | To give agents a fast check, e.g. `go test ./internal/...`. |
| `verify_hint` | `""` | free-form text | Tells the implementer how to verify the project's changes; the implementer, fixer and resolver prompts show it in their "Run these before you finish" section. Empty means none. | When verification needs project knowledge, e.g. which tests to run. |
| `doctor_cmds` | `[]` | list of free-form shell commands | Commands `mill doctor` runs to check the toolchain. Each runs with `sh -c` in its own process group, bounded by 3 minutes; a timeout or a cancel kills the whole group, so a background child (`tool &`) does not keep running. | To make `mill doctor` check tools the gate needs, e.g. `go version`. |
| `broad_checks[].pattern` | none (no rules) | regexp (Go RE2), not empty | Matches gate or check commands that check the whole project. A rule matches when `pattern` matches and `except` does not. | When your whole-project command is not recognised. |
| `broad_checks[].except` | `""` | regexp (Go RE2) | Commands that `pattern` matches but that are not whole-project checks, e.g. `-run`. | To exclude narrowed forms of a broad command. |
| `covering_checks[].pattern` | none (no rules) | regexp (Go RE2), not empty | Matches commands that cover the task's checks. | When a broad command makes running the task's own checks redundant. |
| `covering_checks[].except` | `""` | regexp (Go RE2) | Commands `pattern` matches that are not covering. | To exclude narrowed forms of a covering command. |
| `rerun.match` | none (`rerun` off) | regexp (Go RE2) with a named group `args` | Gate commands that can be re-run on only their failed tests; `args` is the part of the command that is kept. Required when `rerun` is set. | To re-run only failed tests instead of the whole command. |
| `rerun.except` | `""` | regexp (Go RE2) | Commands not to re-run this way. | To skip commands that are already narrowed, e.g. `-run`. |
| `rerun.cmd` | none | free-form command template with `{tests}` and `{args}`; not empty when `rerun` is set | The re-run command. | Together with `rerun.match`. |
| `rerun.test` | `""` | free-form template that contains `{test}` | Per-test template, e.g. `--tests '{test}'`, so a narrowed re-run also works for commands `rerun.match` does not cover, such as `make check`. | When the test runner selects tests with a flag per test. |
| `rerun.module` | `""` | free-form template that contains `{module}` | Per-module template, e.g. `:{module}:test`. | For multi-module builds where tests are selected per module. |
| `rerun.stress` | `""` | free-form template that contains `{tests}` | Command that runs the named tests while the machine is overloaded, e.g. `make stress TESTS={tests} PKGS='{args}'`. Empty means none. Gate re-runs do not use it. | To check that a test passes under load. |
| `skip_patterns[].files` | none (no rules) | list of git pathspec globs, e.g. `*_test.go`, `*/src/test/*.java` | Files searched for skipped tests. | To make mill notice skipped tests in your language. |
| `skip_patterns[].pattern` | none | regexp (Go RE2), not empty | Marks a skip; the reason is the string literal right after the match. | Together with `files`. |
| `skip_patterns[].comments` | `[]` | list of line prefixes, e.g. `//` | Lines that start with one of them are comments and are ignored. | When your language's comments contain skip-looking text. |
| `skip_patterns[].declarations` | `[]` | list of regexps (Go RE2), each with a named group `class` or `method` | Recognise test declarations, so a skip is attributed to its test. | To report which test is skipped, not only where. |
| `skip_patterns[].not_methods` | `[]` | list of free-form names | Names a declaration's `method` group may capture that are not test methods, e.g. `TestMain`. | When a helper is mistaken for a test. |
| `skip_patterns[].next_declaration` | `false` | `true`, `false` | Attributes a skip on a line without a declaration to the next declaration, as for annotations. | For languages that mark skips with annotations above the test. |

## Merge check

| Key | Default | Accepted values | What it does | When to change it |
| --- | --- | --- | --- | --- |
| `merge_check_cmd` | `""` (off) | free-form shell command, run with `sh -c` | Runs in a throwaway worktree that merges a task that passed its verifier with its verified, unlanded siblings that touch the same directories. Tasks that depend on the task, directly or through other tasks, are left out. A failure sends the task back to pending. | When tasks that pass alone can break each other, e.g. `go vet ./...`. |
| `merge_check_task_checks` | `false` | `true`, `false` | Makes the merge check also run the task checks of the task being checked and of the siblings merged with it, after `merge_check_cmd`. With it, the merge check runs even when `merge_check_cmd` is empty. | When task checks, not only `merge_check_cmd`, should hold on the merged result. |

## Hooks and CI

| Key | Default | Accepted values | What it does | When to change it |
| --- | --- | --- | --- | --- |
| `on_publish` | `""` (no hook) | free-form shell command, run with `sh -c` | Runs when a task's branch is published, to open a pull request on your forge. | To connect mill to GitHub, GitLab or another forge. |
| `on_update` | `""` (no hook) | free-form shell command, run with `sh -c` | Runs when a task's review is updated. | To update the pull request on your forge. |
| `on_event` | `""` (no hook) | free-form shell command, run with `sh -c` | Runs when a task is blocked, fails, is verified or lands, and when something needs you; the document on stdin says which (`MILL_HOOK_EVENT`). `hooks/examples/notify.sh` posts one line to a chat webhook or appends it to a file. | To get notified without watching `mill tui`. |
| `hook_env` | `[]` | list of environment variable names | Extra environment variables passed to hook commands, on top of the built-in allowlist. | When a hook needs a token or webhook URL. |
| `hook_timeout` | `"60s"` | duration > 0 | Bound on each hook command. | When a hook is slow, e.g. a forge API under load. |
| `status` | `""` (no hook) | free-form shell command, run with `sh -c`, that prints a `mill/status@1` JSON document | Reads a published task's review status. | To let mill see review and CI state. |
| `status_interval` | `"2m"` | duration > 0 | How often the status hook runs for a published task. | Shorter for faster reaction; longer to ease API rate limits. |
| `ci_probe_timeout` | `"30m"` | duration > 0 | How long `mill review approve --ci-probe` waits for CI on the probe branch to report. | When your CI takes longer than 30 minutes. |
| `ci_start_grace` | `"10m"` | duration > 0 | How long after a push mill waits for the forge to report any CI status before it reports "no CI run since the push". Read on each pass, so a change applies without a restart. | When your CI takes longer than 10 minutes to start after a push. |
| `ci_reach_cmd` | `""` | free-form shell command | Run with `sh -c` in a detached checkout of a published head to find which packages a code change reaches. `MILL_GATE_CHANGED_FILES` names a file listing the changed paths, one per line; the command prints each reached package or path, separated by newlines or spaces, or `./...` for everything. A non-zero exit, a timeout (2 minutes) or empty output means the reach cannot be decided. The timeout kills the whole process group, so a background child (`tool &`) does not keep running. Empty means mill cannot tell what a code change reaches. A change only to `.md` files or files under `docs/` reaches nothing, whatever this says. | `sh scripts/gate-pkgs.sh` for a Go project that has that script. |
| `ci_fix` | `false` | `true`, `false` | Lets mill send a published task back to its implementer when CI fails on its published head: the failing checks the status hook reports become its findings. Needs a `status` hook. | `true` when you want a red CI to send the task back to be fixed. |

## Keeper

| Key | Default | Accepted values | What it does | When to change it |
| --- | --- | --- | --- | --- |
| `watch_after_run` | `true` | `true`, `false` | `mill run` is one loop: its tasks and the keeper passes of every goal with unlanded verified or published work run in the same process. `true`: the run goes on until every published goal of the repository has landed, and while a goal it covers is blocked on the operator it stays up, idle, and applies the retry requests it gets (`mill run <goal> --retry-blocked`). `false`: the run does only its own work: it makes no merge checks and no keeper passes, and exits when that work is done, even if published goals have not landed; `--no-watch` does the same for one run. | `false` to have `mill run` exit when its work is done and leave published goals to `mill keep`. |
| `auto_watch` | `true` | `true`, `false` | Lets `mill tui` start `mill run` in a repository with published or verified work and no run holding the run lock. | `false` to leave starting the run to the operator. |
| `restart_at_login` | `false` | `true`, `false` | macOS only. At start, `mill run` installs or updates the launchd agent `~/Library/LaunchAgents/<label>.plist` (loaded with `launchctl bootstrap gui/<uid>`), which runs `mill run <goal> --retry-blocked` at login when one goal of the repository has unfinished work, or `mill run --retry-blocked` (every goal) when several have. The agent covers every unfinished goal of the repository, not only the run's. launchd also starts the agent when it is loaded; that start sees the live run and does nothing. Once no goal of the repository has unfinished work, the run unloads the agent (`launchctl bootout`) and deletes the file. Ignored on other systems. | `true` to have an interrupted run (logout, restart, crash) start again at login. |
| `needs_branches` | `["progress/*"]` | list of branch globs (`path.Match` syntax); `[]` lists none | Open PRs from matching branches (PRs opened outside a goal) are listed in Needs you as notes PRs to merge. | To add your own notes branches, or `[]` to turn the listing off. |

## Battery

| Key | Default | Accepted values | What it does | When to change it |
| --- | --- | --- | --- | --- |
| `battery_mode` | `true` | `true`, `false` | On battery power mill runs one agent and one gate at a time: no second agent or gate starts while one runs. Read live. An unreadable power supply means no battery limit applies, and `mill doctor` reports it as a failed `power` check. | `false` to keep the normal parallelism on battery. |
| `battery_min_level` | `20` | integer 0-100 (percent charge) | On battery below this charge no new agent or gate starts; running ones finish. `0` turns the floor off. Read live. | Higher to stop work earlier, `0` to run on battery down to empty. |

Both keys are read live: a running `mill run` applies a change to the agents and gates that start
after it (see [Live and restart-only settings](#live-and-restart-only-settings)).

## [runner]

| Key | Default | Accepted values | What it does | When to change it |
| --- | --- | --- | --- | --- |
| `runner.kind` | `"claude"` | `"claude"`, `"opencode"`, `"codex"`, `"fake"` | Runner of every role not listed in `runner.roles`. `fake` is scripted, spends no tokens and needs `fake_script`. | To run agents on another tool; `fake` for tests. |
| `runner.fake_script` | `""` | free-form path, relative to the repository root; required when a role runs on `fake` | Script the fake runner plays back. | Only with the `fake` runner. |
| `runner.claude_bin` | `"claude"` | free-form executable name or path, looked up on PATH; not empty when a role runs on claude | The claude executable mill starts for each role whose kind is `claude`. `mill doctor` checks this executable (its `--version` and path), not a `claude` found on PATH by itself. | When claude is installed outside PATH or under another name. |
| `runner.attempt_timeout` | `"30m"` | duration > 0 | Bound on one agent run. | Longer for big tasks; shorter to cut off stuck agents sooner. |

## [runner.roles]

| Key | Default | Accepted values | What it does | When to change it |
| --- | --- | --- | --- | --- |
| `runner.roles.<role>` | none (the role uses `runner.kind`) | `<role>` is `planner`, `implementer`, `verifier` or `resolver`; value is `"claude"`, `"opencode"`, `"codex"` or `"fake"`. `fixer` is rejected: fix attempts run on the implementer's runner. | Runner kind for one role. | To split roles across tools, e.g. a different vendor for the verifier. |

## [runner.opencode]

| Key | Default | Accepted values | What it does | When to change it |
| --- | --- | --- | --- | --- |
| `runner.opencode.bin` | `"opencode"` | free-form executable name or path, looked up on PATH; not empty when a role runs on opencode | The opencode executable. | When opencode is installed outside PATH. |
| `runner.opencode.data_dir` | `""` (opencode's own default) | free-form absolute path | Directory opencode keeps its data in. | To isolate opencode's state or credentials from the user's. |
| `runner.opencode.models.<role>` | none | `<role>` is a runner role; value is `provider/model`, both parts not empty. Required for every role that runs on opencode. An entry for `fixer` is accepted and ignored. | Model for a role on opencode. | Whenever a role runs on opencode. |

## [runner.codex]

| Key | Default | Accepted values | What it does | When to change it |
| --- | --- | --- | --- | --- |
| `runner.codex.codex_bin` | `"codex"` | free-form executable name or path, looked up on PATH; not empty when a role runs on codex | The codex executable. | When codex is installed outside PATH. |
| `runner.codex.sandbox` | `"workspace-write"` | `"workspace-write"`, `"danger-full-access"` | codex's sandbox mode for the implementer, the only role that may edit or run commands. The verifier and planner always run with `--sandbox read-only`. | `danger-full-access` only when builds need access the sandbox denies. |
| `runner.codex.add_dirs` | unset (the machine default, resolved by the CLI) | list of absolute paths; `[]` adds none | Extra directories codex may write to. | When builds write outside the worktree, e.g. a shared cache. |
| `runner.codex.models.<role>` | none | `<role>` is a runner role; value is a model slug from `codex debug models`, not empty, without whitespace. Required for every role that runs on codex. An entry for `fixer` is accepted and ignored. | Model for a role on codex. | Whenever a role runs on codex. |

## [host]

| Key | Default | Accepted values | What it does | When to change it |
| --- | --- | --- | --- | --- |
| `host.kind` | `"auto"` | `"auto"`, `"exec"`, `"herdr"`, `"tmux"` | Where worker processes run. `auto` uses herdr inside a herdr pane, else tmux inside tmux, else plain processes; `exec` is plain processes; `herdr` and `tmux` always use that host and fail outside it. | To force a host, e.g. `exec` for scripts and CI. |
| `host.tmux_bin` | `"tmux"` | free-form executable name or path, looked up on PATH | The tmux executable. | When tmux is installed outside PATH. |
| `host.keep_failed` | `"0s"` | duration >= 0 | How long a failed worker's pane stays open for inspection; `0s` closes it at once. | To read a failed worker's terminal, e.g. `"5m"`. |
| `host.workspace` | `""` (the workspace of the process that starts mill, `HERDR_WORKSPACE_ID`) | free-form herdr workspace label or id, not blank | herdr only: workspace where every agent and gate tab opens. | To collect mill's tabs in one workspace whoever starts mill. |

## [models], [sizes] and model_tiers

| Key | Default | Accepted values | What it does | When to change it |
| --- | --- | --- | --- | --- |
| `models.<size>.<complexity>` | `S`: low `haiku`, medium `sonnet`, high `opus`; `M`: low `sonnet`, medium `opus`, high `opus`; `L`: none | `<size>` is `S`, `M` or `L`; `<complexity>` is `low`, `medium` or `high`; value is a free-form model name or alias, not empty | Model for a task of that size and complexity. A file with `[models]` uses only its entries, and a task whose size and complexity have no entry has no model. | To use other models, or to add `L`. |
| `sizes.<size>.model` | none (legacy) | `<size>` is `S`, `M` or `L`; value is a free-form model name, not empty | Legacy mapping that gives every complexity of a size one model. Used only when the file has no `[models]`. | Not for new configs; use `models`. |
| `model_tiers` | `["haiku", "sonnet", "opus"]` | non-empty list of free-form, distinct, non-empty family names | Model families from cheapest to strongest. A model belongs to the first tier whose name it contains; retries and verifiers move up this list. | When you use model families with other names. |

## [roles]

| Key | Default | Accepted values | What it does | When to change it |
| --- | --- | --- | --- | --- |
| `roles.planner` | `"opus"` | free-form model name or alias, not empty | Model that plans goals. | To trade planning quality for cost. |
| `roles.verifier_min` | `"sonnet"` | free-form model name or alias, not empty | Lowest model a verifier runs on. A verifier runs on the implementer's model or this one, whichever tier is higher. | Raise it for stricter verification; lower it to save cost. |

## [budget]

Limits of `0` or absent mean no limit in that unit. Negative values are errors. `usd` is a number
and `tokens` an integer (underscores are allowed, as in `400_000`). Billable tokens (input,
output and cache writes) are counted.

| Key | Default | Accepted values | What it does | When to change it |
| --- | --- | --- | --- | --- |
| `budget.verifier_share` | `0.25` | number > 0 and <= 1 | Share of a task size's attempt limits reserved before the verifier runs. | When verifiers need more or less of an attempt's budget. |
| `budget.attempt.usd` | `2.0` | number >= 0 | USD limit of one attempt. | Raise it when attempts stop on budget; lower it to cap spend. |
| `budget.attempt.tokens` | `400000` | integer >= 0 | Token limit of one attempt. | As `budget.attempt.usd`. |
| `budget.size.<size>.attempt.usd` | `S`: `1.0`; `M`: `3.0`; `L`: none | `<size>` is `S`, `M` or `L`; number >= 0 | USD limit of one attempt for tasks of that size; a non-zero value replaces `budget.attempt.usd`. | When a size needs more or less than the general limit. |
| `budget.size.<size>.attempt.tokens` | `S`: `200000`; `M`: `600000`; `L`: none | `<size>` is `S`, `M` or `L`; integer >= 0 | Token limit of one attempt for tasks of that size; a non-zero value replaces `budget.attempt.tokens`. | As above. |
| `budget.task.usd` | `8.0` | number >= 0 | USD limit over all attempts of one task. | To cap what one task may spend. |
| `budget.task.tokens` | `0` (no limit) | integer >= 0 | Token limit over all attempts of one task. | To cap tokens per task. |
| `budget.goal.usd` | `0` (no limit) | number >= 0 | USD limit over all tasks of one goal. | To cap what one goal may spend. |
| `budget.goal.tokens` | `6000000` | integer >= 0 | Token limit over all tasks of one goal. | Raise it for large goals. |

## [prices]

Built-in rates cover the Claude 5 models. Prices are USD per million tokens and are used to
estimate the cost of runs that end without a result from claude. Quote a key that is a full model
id with a slash: `[prices."opencode/glm-5.3"]`.

| Key | Default | Accepted values | What it does | When to change it |
| --- | --- | --- | --- | --- |
| `prices.<model>.input` | built-in rate of the model, if any | `<model>` is a free-form model alias or id; number >= 0 | Price of input tokens. | When a model is not in the built-in table or its price changed. |
| `prices.<model>.output` | built-in rate of the model, if any | number >= 0 | Price of output tokens. | As above. |
| `prices.<model>.cache_write_5m` | built-in rate of the model, if any | number >= 0 | Price of cache writes with a 5-minute lifetime. | As above. |
| `prices.<model>.cache_write_1h` | built-in rate of the model, if any | number >= 0 | Price of cache writes with a 1-hour lifetime. | As above. |
| `prices.<model>.cache_read` | built-in rate of the model, if any | number >= 0 | Price of cache reads. | As above. |

## Removed keys

These keys are no longer settings: mill always uses the fixed value. A file that sets a removed
key to its fixed value still loads, with a warning that says to delete the line; a file that sets
it to any other value fails to load with an error that names the key, the fixed behaviour and the
line to delete.

| Key | Fixed value | Why |
| --- | --- | --- |
| `start_children_on` | `"verified"` | A dependent task always starts once its parents are verified. |
| `gate_rerun` | `true` | The gate always re-runs failed commands once. A command that then passes is flaky: at the task gate it blocks the task (without using an attempt) and mill proposes the fix as a draft goal. |
| `gate_check_base` | `true` | The gate always runs still-failing commands on the task's starting point, so a check that is already broken there blocks the task instead of becoming a finding. |
| `budget.count` | `"billable"` | Budget limits always count billable tokens (input, output and cache writes). |
| `runner.api_timeout` | `"15m"` | Each API request of a claude run is bounded by 15 minutes. |
| `gate_load_wait` | `"60m"` | A gate waits up to 60 minutes for the load to drop below `gate_max_load`; meanwhile the scheduler starts no agent. |
| `merge_check_interval` | `"1m"` | Pace of `mill run`'s merge checks: each merge check lands merged reviews and then runs a full keeper pass over every goal with unlanded verified or published work. It also sets the CI polling interval of `mill run`: the CI status of each published head is polled on its own timer at this same interval, one minute apart. `mill keep --watch` has its own `--interval`. |
| `watch_interval` | `"1m"` | The loop of `mill run` looks for new work (goals published meanwhile, tasks added to a goal) every minute, makes sure a keeper pass ran in that time and prints it in its `Watching ... (every 1m0s)` line. It does not pace the keeper passes of the run (`merge_check_interval` does); `mill keep --watch` has its own `--interval`. |

## Live and restart-only settings

A running `mill run` reloads `.mill/config.toml` when its modification time or size changes, and
applies it to the attempts, gates and keeper passes that start afterwards. Running attempts keep
their values.

- Live: every setting except the ones below, including `check_cmd`, `max_parallel`, `max_attempts`,
  `gate_*`, `battery_mode`, `battery_min_level`, `budget.*` and the models and `attempt_timeout` of the runners.
- Restart only: `worktree_root`, `base_branch`, `remote`, `host.*`, `runner.kind`, `runner.roles`,
  `runner.fake_script`, `runner.claude_bin`, `runner.opencode.bin`, `runner.opencode.data_dir`,
  `runner.codex.codex_bin`, `runner.codex.sandbox` and `runner.codex.add_dirs`. A change prints a
  warning and the run keeps the old values.
- `gate_max_load` applies live to every gate: the attempt, publish, move, keeper and combined check
  gates each re-read it on every poll of their load wait. Raising it releases a waiting gate; lowering it
  holds back the gates that start after the change. The wait limit, `gate_load_wait`, is fixed at `60m`
  (see [Removed keys](#removed-keys)) and is re-read the same way.

A file that fails to load prints a warning and the run keeps the previous config. Other commands
read the file each time they start. See [REFERENCE.md](REFERENCE.md#config-reload-during-mill-run).
