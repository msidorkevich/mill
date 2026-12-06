package hook

import (
	"reflect"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
)

func TestMissingEnvReportsUnsetAndEmptyNames(t *testing.T) {
	t.Parallel()
	vars := map[string]string{"SET": "x", "EMPTY": ""}
	get := func(k string) string { return vars[k] }
	cfg := config.Config{OnPublish: "true", HookEnv: []string{"SET", "EMPTY", "UNSET"}}
	if got, want := MissingEnv(cfg, get), []string{"EMPTY", "UNSET"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("on_publish: got %v, want %v", got, want)
	}
	cfg = config.Config{OnUpdate: "true", HookEnv: []string{"UNSET"}}
	if got := MissingEnv(cfg, get); !reflect.DeepEqual(got, []string{"UNSET"}) {
		t.Fatalf("on_update: got %v", got)
	}
}

func TestMissingEnvIsEmptyWithoutHooks(t *testing.T) {
	t.Parallel()
	cfg := config.Config{HookEnv: []string{"UNSET"}}
	if got := MissingEnv(cfg, func(string) string { return "" }); len(got) != 0 {
		t.Fatalf("got %v, want none", got)
	}
}

func TestMissingEnvIsEmptyWhenAllSet(t *testing.T) {
	t.Parallel()
	cfg := config.Config{OnPublish: "true", HookEnv: []string{"A"}}
	if got := MissingEnv(cfg, func(string) string { return "v" }); len(got) != 0 {
		t.Fatalf("got %v, want none", got)
	}
}
