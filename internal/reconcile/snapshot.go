package reconcile

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// Deps is what Read and Recheck read from. The caller fetches the remote before Read.
type Deps struct {
	Store *store.Store
	Cfg   config.Config
	Paths project.Paths
	Goal  string   // only this goal's tasks; empty means every goal
	Tasks []string // only these tasks (full ids); empty means every task of the goals
	// DetectMerge is the merge detection of task id (syncer's, injected so that reconcile does
	// not import syncer): how its published commit reached the remote base branch and the
	// base-branch commit that brought it there, both "" when it has not. It is also the
	// detection publish.ParentState runs on a published parent. Required.
	DetectMerge func(ctx context.Context, id string) (method, commit string, err error)
	// Fetch fetches remote in dir before a re-check; nil means gitx.Fetch.
	Fetch func(ctx context.Context, dir, remote string) error
	// Sleep waits between fetch attempts; nil means gitx.SleepContext.
	Sleep func(ctx context.Context, d time.Duration) error
	// Now is the clock the fetch freshness runs on; nil means time.Now.
	Now func() time.Time
	// MergeRecheckInterval is how long a fetch stays fresh for Recheck; zero means
	// DefaultMergeRecheckInterval, a negative value fetches before every re-check.
	MergeRecheckInterval time.Duration
	// Fetched is when the pass last fetched, shared by its Read and Recheck calls: Read counts
	// the caller's fetch, and Recheck fetches only once it is older than MergeRecheckInterval.
	// nil fetches before every re-check.
	Fetched *Fetched
	// BeforeAct is a test seam: Recheck calls it first, between the decision and the
	// re-check, so that a test can change the task or the remote as a concurrent process
	// would. nil in production.
	BeforeAct func(Action)
}

// DefaultMergeRecheckInterval is how often, at most, a pass fetches the remote again to
// re-check a task before acting on it. The caller's fetch before Read counts.
const DefaultMergeRecheckInterval = time.Minute

// Fetched records when a pass last fetched the remote. The zero value has not fetched.
type Fetched struct {
	mu   sync.Mutex
	last time.Time
}

func (d Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d Deps) check() error {
	if d.Store == nil {
		return errors.New("reconcile: Deps.Store is not set")
	}
	if d.DetectMerge == nil {
		return errors.New("reconcile: Deps.DetectMerge is not set")
	}
	return nil
}

func (d Deps) publishOptions() publish.Options {
	return publish.Options{Store: d.Store, Cfg: d.Cfg, Paths: d.Paths, DetectLanding: d.DetectMerge}
}

// Read builds the Snapshot of the goals and tasks d selects from the store and the repo,
// reading every task once. It runs after the caller fetched the remote and reads the base tip
// from the remote-tracking branch. A parent whose forge state cannot be told is left out of
// Task.Parents (ForgeUnknown); any other failure is an error.
func Read(ctx context.Context, d Deps) (Snapshot, error) {
	if err := d.check(); err != nil {
		return Snapshot{}, err
	}
	if d.Fetched != nil {
		d.Fetched.mu.Lock()
		d.Fetched.last = d.now()
		d.Fetched.mu.Unlock()
	}
	root, remote, base := d.Paths.Root, d.Cfg.Remote, d.Cfg.BaseBranch
	upstream := "refs/remotes/" + remote + "/" + base
	tip, err := gitx.RevParse(ctx, root, upstream)
	if err != nil {
		return Snapshot{}, fmt.Errorf("read the tip of %s/%s: %w; fetch %s, then run the pass again", remote, base, err, remote)
	}
	s := Snapshot{Base: base, BaseTip: tip, Remote: remote, Tasks: map[string]Task{}}

	var goals []store.Goal
	if d.Goal != "" {
		g, err := d.Store.GetGoal(ctx, d.Goal)
		if err != nil {
			return Snapshot{}, err
		}
		goals = []store.Goal{g}
	} else if goals, err = d.Store.ListGoals(ctx); err != nil {
		return Snapshot{}, fmt.Errorf("list goals: %w", err)
	}
	var order []string
	for _, g := range goals {
		ts, err := d.Store.GoalTasks(ctx, g.ID)
		if err != nil {
			return Snapshot{}, fmt.Errorf("list the tasks of goal %s: %w", g.ID, err)
		}
		sg := Goal{ID: g.ID}
		for _, t := range ts {
			if len(d.Tasks) > 0 && !slices.Contains(d.Tasks, t.ID) {
				continue
			}
			sg.Order = append(sg.Order, t.ID)
			order = append(order, t.ID)
		}
		s.Goals = append(s.Goals, sg)
	}

	// Every selected task and every dependency of one is loaded once; only the selected tasks
	// are walked, the others are there for their children's decisions.
	for _, id := range order {
		if err := loadTask(ctx, d.Store, s.Tasks, id); err != nil {
			return Snapshot{}, err
		}
		for _, p := range s.Tasks[id].Deps {
			if err := loadTask(ctx, d.Store, s.Tasks, p); err != nil {
				return Snapshot{}, err
			}
		}
	}
	for _, id := range order {
		t := s.Tasks[id]
		if err := d.readRepo(ctx, s, &t); err != nil {
			return Snapshot{}, err
		}
		s.Tasks[id] = t
	}
	return s, nil
}

// loadTask adds task id, its dependencies and its branch row (empty when it has none) to tasks.
func loadTask(ctx context.Context, st *store.Store, tasks map[string]Task, id string) error {
	if _, ok := tasks[id]; ok {
		return nil
	}
	t, err := st.GetTask(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil // a dependency that is gone: Decide skips its children
	}
	if err != nil {
		return fmt.Errorf("load task %s: %w", id, err)
	}
	deps, err := st.TaskDeps(ctx, id)
	if err != nil {
		return fmt.Errorf("load the dependencies of %s: %w", id, err)
	}
	br, err := st.GetBranch(ctx, id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("load the branch of %s: %w", id, err)
	}
	running := false
	if t.Status == store.TaskRunning {
		as, err := st.Attempts(ctx, id)
		if err != nil {
			return fmt.Errorf("load the attempts of %s: %w", id, err)
		}
		running = slices.ContainsFunc(as, func(a store.Attempt) bool { return a.Status == store.AttemptRunning })
	}
	tasks[id] = Task{ID: id, Status: t.Status, RestackBlockedFrom: t.RestackBlockedFrom, Approved: t.Approved, Deps: deps,
		Branch: Branch{Name: br.Name, Base: br.Base, BaseSHA: br.BaseSHA, HeadSHA: br.HeadSHA, GateSHA: br.GateSHA,
			PublishedRef: br.PublishedRef, PublishedSHA: br.PublishedSHA, PublishedOnto: br.PublishedOnto, FlakySHA: br.FlakySHA},
		AttemptRunning: running, PublishBlocked: t.PublishBlocked, PublishBlockCause: t.PublishBlockCause}
	return nil
}

// readRepo sets what the repo, the remote and the merge detection say of t: its ancestry,
// conflicts, published parent commit, review merges, parents' forge states and its own merge.
// Of a failed or pending task it reads only its merge, and only once it was published.
func (d Deps) readRepo(ctx context.Context, s Snapshot, t *Task) error {
	switch {
	case store.IsPublished(t.Status):
	case t.Status == store.TaskVerified, t.Status == store.TaskBlocked, t.Status == store.TaskRunning:
	default:
		return d.readMerge(ctx, t)
	}
	root := d.Paths.Root
	head := t.Branch.HeadSHA
	if head != "" {
		in, err := gitx.IsAncestor(ctx, root, s.BaseTip, head)
		if err != nil {
			return fmt.Errorf("check whether %s holds %s: %w", t.ID, s.Base, err)
		}
		t.BaseInHead = in
		target := ""
		if !in {
			target = s.BaseTip
		}
		if len(t.Deps) == 1 {
			p, ok := s.Tasks[t.Deps[0]]
			if ok && p.Status != store.TaskLanded {
				target = ""
				if p.Branch.HeadSHA != "" {
					if t.ParentInHead, err = gitx.IsAncestor(ctx, root, p.Branch.HeadSHA, head); err != nil {
						return fmt.Errorf("check whether %s holds the head of its parent %s: %w", t.ID, p.ID, err)
					}
					if !t.ParentInHead {
						target = p.Branch.HeadSHA
					}
				}
			}
		}
		if target != "" {
			if t.Conflicts, err = gitx.MergeConflicts(ctx, root, target, head); err != nil {
				return fmt.Errorf("check whether %s merges cleanly with %s: %w", t.ID, strx.ShortN(target, 7), err)
			}
		}
	}
	if t.Status == store.TaskRunning {
		return d.readMerge(ctx, t)
	}
	if pub := t.Branch.PublishedSHA; pub != "" {
		on, err := gitx.RevParse(ctx, root, pub+"^")
		if err != nil {
			return fmt.Errorf("read the parent commit of %s's published commit %s: %w", t.ID, strx.ShortN(pub, 7), err)
		}
		t.PublishedOn = on
		parents, err := d.reviewParents(ctx, s, t)
		if err != nil {
			return err
		}
		for _, p := range parents {
			ref := s.Tasks[p].Branch.PublishedRef
			if ref == "" {
				continue
			}
			in, err := inRemoteBranch(ctx, root, d.Cfg.Remote, ref, pub)
			if err != nil {
				return fmt.Errorf("check whether the review of %s was merged into %s: %w", t.ID, ref, err)
			}
			if in {
				if t.ReviewMergedInto == nil {
					t.ReviewMergedInto = map[string]string{}
				}
				t.ReviewMergedInto[p] = ref
			}
		}
	}
	if err := d.readParents(ctx, s, t); err != nil {
		return err
	}
	return d.readMerge(ctx, t)
}

// readMerge sets t.Merge when the merge detection runs on t (mergeChecked).
func (d Deps) readMerge(ctx context.Context, t *Task) error {
	if !mergeChecked(t.Status, t.Branch.PublishedSHA) {
		return nil
	}
	method, commit, err := d.DetectMerge(ctx, t.ID)
	if err != nil {
		return fmt.Errorf("merge detection for %s: %w", t.ID, err)
	}
	t.Merge = Merge{Method: method, Commit: commit}
	return nil
}

// reviewParents is the dependencies of t and the task whose review branch t was last
// published onto, which it loads into s. t.StackedOn is set when t goes on a published review
// below its verified, empty parent.
func (d Deps) reviewParents(ctx context.Context, s Snapshot, t *Task) ([]string, error) {
	parents := t.Deps
	if on, ok := strings.CutPrefix(t.Branch.PublishedOnto, gitx.ReviewPrefix); ok && !slices.Contains(parents, on) {
		if err := loadTask(ctx, d.Store, s.Tasks, on); err != nil {
			return nil, err
		}
		parents = append(slices.Clip(parents), on)
	}
	if len(t.Deps) != 1 {
		return parents, nil
	}
	if p := s.Tasks[t.Deps[0]]; p.Status != store.TaskVerified || !p.Approved {
		return parents, nil
	}
	on, err := publish.StackedOn(ctx, d.publishOptions(), t.ID)
	if err != nil {
		return nil, fmt.Errorf("find the review %s is stacked on: %w", t.ID, err)
	}
	if on != "" {
		if err := loadTask(ctx, d.Store, s.Tasks, on); err != nil {
			return nil, err
		}
	}
	t.StackedOn = on
	return parents, nil
}

// readParents sets t.Parents from publish.ParentState when a parent of t, or the task it is
// stacked on through an empty parent, is published.
func (d Deps) readParents(ctx context.Context, s Snapshot, t *Task) error {
	if t.StackedOn == "" && !slices.ContainsFunc(t.Deps, func(p string) bool { return store.IsPublished(s.Tasks[p].Status) }) {
		return nil
	}
	ps, err := publish.ParentState(ctx, d.publishOptions(), t.ID)
	if undecided(err) {
		return nil // ForgeUnknown: Decide does not re-publish into it
	}
	if err != nil {
		return fmt.Errorf("check the published parent of %s: %w", t.ID, err)
	}
	if f, ok := forgeOf(ps.State); ok {
		t.Parents = map[string]ParentForge{ps.ParentID: f}
	}
	return nil
}

// undecided reports whether err is a parent check that could not tell the parent's state: the
// remote or the forge did not answer, or the task is not stacked on its parent's review yet.
func undecided(err error) bool {
	var ce *publish.ParentCheckError
	var re *publish.RefusedError
	return errors.As(err, &ce) || errors.As(err, &re)
}

// forgeOf is the ParentForge of a parent state; ok is false for ParentNone.
func forgeOf(st publish.ParentStatus) (ParentForge, bool) {
	switch st {
	case publish.ParentOpen:
		return ForgeOpen, true
	case publish.ParentMergedLanded, publish.ParentMergedNotInBase:
		return ForgeMerged, true
	case publish.ParentGone:
		return ForgeGone, true
	}
	return ForgeUnknown, false
}

// inRemoteBranch reports whether commit is in the remote-tracking branch remote/branch; false
// when that branch was not fetched.
func inRemoteBranch(ctx context.Context, root, remote, branch, commit string) (bool, error) {
	ref := "refs/remotes/" + remote + "/" + branch
	sha, err := gitx.Run(ctx, root, "for-each-ref", "--format=%(objectname)", ref)
	if err != nil {
		return false, fmt.Errorf("look up %s: %w", ref, err)
	}
	if sha == "" {
		return false, nil
	}
	return gitx.IsAncestor(ctx, root, commit, sha)
}
