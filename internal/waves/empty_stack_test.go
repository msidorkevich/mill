package waves

import (
	"slices"
	"testing"
)

func TestEmptyStackChildComesAfterTheReviewItTargets(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.goal([]string{"a"}, []string{"b", "a"}, []string{"c", "b"})
	a, b, c := g+"/a", g+"/b", g+"/c"
	f.publish(a, "main", "")
	f.approve(b)
	f.publish(c, "review/"+a, "")
	doc, err := Compute(f.ctx, f.s, "main", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Rounds) != 2 || doc.Rounds[1].Tasks[0].TaskID != c || !slices.Contains(doc.Rounds[1].Tasks[0].WaitFor, a) {
		t.Errorf("rounds = %+v, want %s in the second one, waiting for %s", doc.Rounds, c, a)
	}
}
