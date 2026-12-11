package publish

import (
	"context"
	"strings"
	"testing"
)

func TestPublishMessageDefaultTemplateGivesFullText(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, bare, br := fixture(t)
	res, err := Publish(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	repoID, _, err := o.Store.StoredRepoID(ctx, o.Paths.Root)
	if err != nil {
		t.Fatal(err)
	}
	want := "Write x\n" +
		"\n" +
		"Task: t1\n" +
		"Stacked on main @" + br.BaseSHA[:8] + "\n" +
		"\n" +
		"Acceptance:\n" +
		"- x exists\n" +
		"\n" +
		"Gate: gate passed at " + br.HeadSHA[:8] + "\n" +
		"  true\n" +
		"  test -f x.txt\n" +
		"\n" +
		"Verifier: pass: fine\n" +
		"Cost: $0.00 over 0 attempt(s)\n" +
		"\n" +
		"Mill-Task: t1\n" +
		"Mill-Repo: " + repoID + "\n" +
		"Mill-Base: " + br.BaseSHA
	if got := git(t, bare, "log", "-1", "--format=%B", res.SHA); got != want {
		t.Errorf("message =\n%s\nwant\n%s", got, want)
	}
}

func TestPublishMessageCustomTemplateKeepsTrailers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, bare, br := fixture(t)
	o.Cfg.CommitMessage = "{{.Title}} ({{.TaskID}})\n\n{{range .Acceptance}}* {{.}}\n{{end}}Verifier: {{.Verdict}}\n"
	res, err := Publish(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	repoID, _, err := o.Store.StoredRepoID(ctx, o.Paths.Root)
	if err != nil {
		t.Fatal(err)
	}
	msg := git(t, bare, "log", "-1", "--format=%B", res.SHA)
	if strings.Contains(msg, "Cost") {
		t.Errorf("custom message has a cost line:\n%s", msg)
	}
	want := "Write x (t1)\n\n* x exists\nVerifier: pass\n\nMill-Task: t1\nMill-Repo: " + repoID + "\nMill-Base: " + br.BaseSHA
	if msg != want {
		t.Errorf("message =\n%s\nwant\n%s", msg, want)
	}
	trailers := git(t, bare, "log", "-1", "--format=%(trailers:only,unfold)", res.SHA)
	if wantT := "Mill-Task: t1\nMill-Repo: " + repoID + "\nMill-Base: " + br.BaseSHA; trailers != wantT {
		t.Errorf("git trailers =\n%s\nwant\n%s", trailers, wantT)
	}
}

func TestPublishHookDescriptionIsRenderedPRDescription(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Defaults: the description is the commit body without its subject and trailers.
	o, bare, _ := fixture(t)
	log := hookLog(t, &o)
	res, err := Publish(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	docs := hookDocs(t, log)
	if len(docs) != 1 {
		t.Fatalf("hook documents = %v, want one", docs)
	}
	desc, _ := docs[0]["description"].(string)
	body := git(t, bare, "log", "-1", "--format=%b", res.SHA)
	want, _, ok := strings.Cut(body, "\n\nMill-Task:")
	if !ok {
		t.Fatalf("commit body has no trailers:\n%s", body)
	}
	if desc != want {
		t.Errorf("description =\n%q\nwant the commit body without subject and trailers\n%q", desc, want)
	}
	if strings.Contains(desc, "Mill-") {
		t.Errorf("description has Mill-* trailers:\n%s", desc)
	}
	if docs[0]["title"] != "Write x" {
		t.Errorf("hook title = %v, want the task title", docs[0]["title"])
	}

	// A custom pr_description is what the hook gets.
	o2, _, _ := fixture(t)
	log2 := hookLog(t, &o2)
	o2.Cfg.PRDescription = "Implements {{.TaskID}}: {{.Verdict}}"
	if _, err := Publish(ctx, o2); err != nil {
		t.Fatal(err)
	}
	docs = hookDocs(t, log2)
	if len(docs) != 1 || docs[0]["description"] != "Implements t1: pass" || docs[0]["title"] != "Write x" {
		t.Errorf("hook documents = %v, want description %q and title %q", docs, "Implements t1: pass", "Write x")
	}
}
