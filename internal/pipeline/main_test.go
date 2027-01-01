package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/testenv"
)

// The repositories the setups of this package start from: branch main with one commit,
// "initial". They are exported for the tests of package pipeline_test.
var (
	// PipelineTmplReadme holds a README and a .gitignore of mill's files.
	PipelineTmplReadme = pipelineTmplRepo(map[string]string{"README": "hi\n", ".gitignore": pipelineTmplIgnore})
	// PipelineTmplIgnore holds only the .gitignore.
	PipelineTmplIgnore = pipelineTmplRepo(map[string]string{".gitignore": pipelineTmplIgnore})
	// PipelineTmplGoMod holds a Go module's go.mod and the .gitignore.
	PipelineTmplGoMod = pipelineTmplRepo(map[string]string{"go.mod": "module example.com/m\n\ngo 1.21\n", ".gitignore": pipelineTmplIgnore})
)

const pipelineTmplIgnore = ".mill/runs/\n.mill/mill.db*\n"

// pipelineTmplRepo is a template of a repository whose first commit holds files.
func pipelineTmplRepo(files map[string]string) *testenv.RepoTemplate {
	return testenv.NewRepoTemplate(func(root string) error {
		ctx := context.Background()
		if _, err := gitx.Run(ctx, root, "init", "-q", "-b", "main"); err != nil {
			return err
		}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
				return err
			}
		}
		_, err := gitx.CommitAll(ctx, root, "initial")
		return err
	})
}

// TestMain keeps every git the tests start from running background maintenance.
func TestMain(m *testing.M) {
	if err := testenv.DisableGitMaintenance(); err != nil {
		panic(err)
	}
	if err := testenv.DisableLoadWait(); err != nil {
		panic(err)
	}
	storetest.UseTemplate()
	os.Exit(m.Run())
}
