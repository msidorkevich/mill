![mill: a watermill whose wheel is a task graph, turning tasks into branches](docs/images/mill-hero.png)

# mill

A deterministic harness that turns a goal into a graph of tasks, runs a coding agent for each
task in isolation, checks the result with your project's gate and an independent verifier, and
delivers each task as its own branch for you to review and merge in your forge.

mill is a Go CLI. A planner agent splits a goal into tasks with specs, acceptance criteria, checks
and the files each task owns. After you approve the plan, mill runs an implementer agent for every
task in its own git worktree, in dependency order, runs your project's gate (`check_cmd`, for
example `make check`) and an independent verifier on the result, and retries with the findings
when either fails. Each verified task becomes a branch, published as a pull request (stacked on its
parent when it continues one), that you review and merge in your forge; `mill sync` and `mill keep`
then keep the remaining branches mergeable until the whole goal has landed.

Status: **M6 (extensions) in progress**: the single-task pipeline, goals, review, publishing, `mill keep`, `mill tui`, the herdr host, forge hooks and CI status. See [docs/PROGRESS.md](docs/PROGRESS.md).

## Requirements

- Go 1.27+ (to build mill)
- git 2.40+
- a runner CLI, logged in: `claude` (Claude Code, the default), `opencode` or `codex`
  (see [Runners](docs/GUIDE.md#runners))
- optional: `gh` or another forge CLI for the publish hooks, and
  [gotestsum](https://github.com/gotestyourself/gotestsum) for live progress in `make check`

mill runs on macOS and Linux.

## Install and build

```sh
make check     # gofmt, go vet, go test (zero tokens, no network)
make build     # bin/mill
make install   # go install (only from a merged main)
```

Git resolution, gotestsum, CI and Linux notes are in [Build and test](docs/GUIDE.md#build-and-test).

## Quick start

Set up mill in your repository and check it:

```sh
cd your-repo
mill init      # creates .mill/ (config.toml, .gitignore, runs/) and opens the shared store
mill doctor    # checks git, repo, config, database, runner, host; --json for scripts
```

`mill init` picks a toolchain profile (`go`, `gradle` or none) and writes `.mill/config.toml`. Set
`check_cmd` there to your project's gate (for example `make check`), commit `.mill/config.toml` and
`.mill/.gitignore`, and run `mill doctor` until it passes. To publish pull requests, set the
publish hooks, for example the GitHub ones shipped in `hooks/github/`
(see [Publish hooks](docs/REFERENCE.md#publish-hooks)).

Plan a goal, read the plan and approve it:

```sh
mill plan "add a --json flag to list"   # the planner writes a plan as draft goal g1
mill plan show g1                       # the task graph, specs, checks, models and estimated cost
mill plan edit g1                       # optional: change the plan in $EDITOR
mill plan approve g1                    # create the goal's tasks
```

Run it. Each task is implemented in its own worktree, gated, verified and retried on failure:

```sh
mill run g1          # run the goal's tasks in dependency order
mill watch g1        # in another terminal: running attempts, tokens and cost
mill tui             # or the dashboard: goals, tasks, logs and action keys
mill needs           # what waits for you, with the command for each item
```

Review the verified tasks and publish them:

```sh
mill review                          # verified and published tasks
mill review show g1/a --diff         # spec, verdict, gate, cost and the diff
mill review changes g1/a -m "text"   # send it back with findings for another attempt
mill review approve --goal g1        # publish every verified task as a review branch and PR
mill review comments g1/a           # PR comments on a published task; confirmed ones go back with review changes --comments
```

Merge the pull requests in your forge, parents first (`mill review waves` lists the merge rounds).
After each merge:

```sh
mill sync            # mark merged tasks landed, restack and re-publish their children
mill keep --watch    # or keep this running: it syncs, restacks and resolves conflicts for you
mill goal show g1    # the goal is landed once every task is merged
```

A blocked task says why in `mill task show <id>`; fix the cause and run
`mill run g1 --retry-blocked`. Single tasks without a plan run with `mill task run --file task.json`.
The whole workflow is in the [guide](docs/GUIDE.md).

## Documentation

- [docs/GUIDE.md](docs/GUIDE.md): operating mill: the shared store and backups, tasks, plans and
  goals, the goal workflow, reviewing, publishing and syncing, `mill keep`, the TUI, `mill needs`,
  hosts, models, runners, and build and test details.
- [docs/REFERENCE.md](docs/REFERENCE.md): the contracts: test reports, toolchain profiles,
  publish hooks, CI status and the status hook, versioned JSON documents and the event stream.
- [docs/CONFIG.md](docs/CONFIG.md): every `.mill/config.toml` key with its default, accepted
  values and when to change it.
- [docs/REQUIREMENTS.md](docs/REQUIREMENTS.md): what mill must do.
- [docs/MILESTONES.md](docs/MILESTONES.md): the milestones.
- [docs/PROGRESS.md](docs/PROGRESS.md): what is done.

## License

mill is released under the [MIT License](LICENSE).
