package pipeline

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/sysload"
)

// liveCfgSource is a config a test changes while tasks run.
type liveCfgSource struct {
	mu  sync.Mutex
	cfg config.Config
}

func (l *liveCfgSource) get() config.Config {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cfg
}

func (l *liveCfgSource) setGoalBudget(usd float64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cfg.Budget.Goal = budget.Limits{USD: usd}
}

func TestLiveCfgRunningTaskKeepsItsConfigAndTheNextTaskTakesTheNewOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := reserveSetup(t, map[string]runner.Script{"g1/a": reservePass("a.txt", 0.5), "g1/b": reservePass("b.txt", 0.1)})
	live := &liveCfgSource{cfg: e.p.Cfg}
	e.p.Config = live.get
	// The goal budget drops below what a already spent while a's implementer runs: a, which
	// started with $3, still runs its verifier.
	e.p.Runner = &reserveRunner{inner: e.fake, after: func(_ context.Context, req runner.Request) {
		if req.TaskID == "g1/a" && req.Role == runner.RoleImplementer {
			live.setGoalBudget(0.2)
		}
	}}
	a, err := e.p.Run(ctx, "g1/a")
	if err != nil || a.Status != store.TaskVerified {
		t.Fatalf("a = %+v, %v\n%s", a, err, e.out)
	}
	b, err := e.p.Run(ctx, "g1/b")
	if err != nil || b.Status != store.TaskBlocked || !strings.HasPrefix(b.Reason, "goal budget exhausted for g1: spent ") ||
		!strings.Contains(b.Reason, "$0.20") {
		t.Fatalf("b = %+v, %v, want blocked by the new goal budget of $0.20\n%s", b, err, e.out)
	}
	if n := reserveCalls(e, "g1/b", runner.RoleImplementer); n != 0 {
		t.Fatalf("b's implementer ran %d times", n)
	}
}

func TestLiveCfgSnapshotCopiesEveryField(t *testing.T) {
	t.Parallel()
	paths := project.PathsAt(t.TempDir())
	p := &Pipeline{Store: openGateTestStore(t, paths), Paths: paths, Runner: runner.NewFake(runner.Script{}), Host: host.NewExec(), Out: &strings.Builder{}, LoadProbe: sysload.NewFake(0, sysload.Memory{}, 1)}
	pipelineGateExecutor(t, p)
	v := reflect.ValueOf(p).Elem()
	// Give every field but the lock a non-zero value, so a field snapshot leaves out shows.
	for i := 0; i < v.NumField(); i++ {
		f := v.Type().Field(i)
		if f.Name == "outMu" || f.Name == "parent" || f.Name == "Cfg" {
			continue
		}
		fv := reflect.NewAt(f.Type, v.Field(i).Addr().UnsafePointer()).Elem()
		switch f.Type.Kind() {
		case reflect.Func:
			fv.Set(reflect.MakeFunc(f.Type, func([]reflect.Value) []reflect.Value { return nil }))
		case reflect.Pointer:
			fv.Set(reflect.New(f.Type.Elem()))
		case reflect.Interface:
			// Set in the literal above.
		case reflect.Slice:
			fv.Set(reflect.MakeSlice(f.Type, 1, 1))
		case reflect.String:
			fv.SetString("x")
		case reflect.Int, reflect.Int64:
			fv.SetInt(7)
		case reflect.Chan:
			fv.Set(reflect.MakeChan(reflect.ChanOf(reflect.BothDir, f.Type.Elem()), 0).Convert(f.Type))
		case reflect.Struct:
			// Paths: set its first string field.
			fv.Field(0).SetString("x")
		default:
			t.Fatalf("field %s of kind %s: extend this test", f.Name, f.Type.Kind())
		}
	}
	q := p.snapshot(config.Config{MaxParallelGates: 4})
	qv := reflect.ValueOf(q).Elem()
	for i := 0; i < v.NumField(); i++ {
		name := v.Type().Field(i).Name
		switch name {
		case "outMu":
			continue
		case "Cfg":
			if q.Cfg.MaxParallelGates != 4 {
				t.Fatalf("snapshot Cfg = %+v", q.Cfg)
			}
			continue
		case "Config":
			if !qv.Field(i).IsNil() {
				t.Fatal("snapshot keeps Config: it would take a new config mid-task")
			}
			continue
		case "parent":
			if q.parent != p {
				t.Fatal("snapshot does not write under its pipeline's lock")
			}
			continue
		}
		if qv.Field(i).IsZero() {
			t.Errorf("snapshot leaves out field %s", name)
		}
	}
}
