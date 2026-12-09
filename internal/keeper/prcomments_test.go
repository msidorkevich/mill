package keeper

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
)

// keeperPRCommentsSetup publishes g1/a and configures a status hook that reports success for
// status queries and prints the scripted document for pr-comments queries.
func keeperPRCommentsSetup(t *testing.T) (*env, string) {
	t.Helper()
	e := setup(t, "true", nil)
	if _, err := publish.Publish(context.Background(), publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID}); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "comments.json")
	e.o.Cfg.Status = `if grep -q '"event":"pr-comments"'; then cat '` + script + `'; else echo '{"schema":"` + hook.StatusSchema + `","state":"success","checks":[]}'; fi`
	e.o.Cfg.StatusInterval = config.Duration{Duration: time.Minute}
	e.o.Now = func() time.Time { return time.Unix(0, 0) }
	return e, script
}

func keeperPRCommentsScript(t *testing.T, path string, comments ...hook.PRComment) {
	t.Helper()
	if comments == nil {
		comments = []hook.PRComment{}
	}
	b, err := json.Marshal(hook.PRCommentsDocument{Schema: hook.PRCommentsSchema, Comments: comments})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestKeeperPRCommentsSendsBackForgeConfirmedComment(t *testing.T) {
	e, script := keeperPRCommentsSetup(t)
	keeperPRCommentsScript(t, script, hook.PRComment{ID: "c1", Author: "rev", Body: "rename this", Confirmed: true})

	e.pass(t)
	if !strings.Contains(e.out.String(), taskID+": sent back with 1 confirmed PR comment(s)") {
		t.Fatalf("pass output lacks the send-back line:\n%s", e.out)
	}
	tk, err := e.o.Store.GetTask(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskPending {
		t.Fatalf("%s is %s, want pending", taskID, tk.Status)
	}
}

func TestKeeperPRCommentsLeavesUnconfirmedCommentsAlone(t *testing.T) {
	e, script := keeperPRCommentsSetup(t)
	keeperPRCommentsScript(t, script, hook.PRComment{ID: "c1", Author: "rev", Body: "rename this"})

	e.pass(t)
	tk, err := e.o.Store.GetTask(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskPublished {
		t.Fatalf("%s is %s, want published", taskID, tk.Status)
	}
	list, err := e.o.Store.ListPRComments(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].State != store.PRCommentNew {
		t.Fatalf("comments = %+v, want c1 new", list)
	}
}
