package store

// A store opened with Options.Repo lists only the rows of that repository: the queries that
// span goals filter tasks (and the attempts, branches and claims of those tasks) on
// tasks.repo_root. A row without a repository (repo_root '') belongs to every store, as
// otherRepo treats it. An unscoped store lists every row. Gate slots are machine-wide and are
// never scoped.

// repoCond returns an SQL condition that keeps the rows whose repo_root column col belongs to
// the store's repository; it always holds for an unscoped store. Pass repoArgs() for its
// placeholders.
func (s *Store) repoCond(col string) string {
	return `(? = '' OR ` + col + ` IN ('', ?))`
}

// repoTaskCond returns an SQL condition that keeps the rows whose task id column col names a
// task of the store's repository. Pass repoArgs() for its placeholders.
func (s *Store) repoTaskCond(col string) string {
	return `(? = '' OR ` + col + ` IN (SELECT id FROM tasks WHERE repo_root IN ('', ?)))`
}

// repoArgs returns the placeholder values of repoCond and repoTaskCond.
func (s *Store) repoArgs() []any {
	return []any{s.repo.Root, s.repo.Root}
}

// withRepo appends repoArgs to args.
func (s *Store) withRepo(args ...any) []any {
	return append(args, s.repoArgs()...)
}
