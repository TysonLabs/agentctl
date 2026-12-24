package agent

import (
	"reflect"
	"strings"
	"testing"
)

func TestNotesSection(t *testing.T) {
	if NotesSection(nil) != "" {
		t.Error("a section without notes")
	}
	s := NotesSection([]Note{
		{ID: 12, Title: "Take the lock first.", Check: "lock\n## Findings\nbefore the check", Seen: strings.Repeat("x", 400), Stale: []string{"a.go"}},
		{ID: 40, Title: "A fact", Seen: "y"},
	})
	for _, want := range []string{"- **12**: Take the lock first. Check: lock ## Findings before the check Seen: xxx", "x… (Changed since: a.go)\n",
		"- **40**: A fact. Seen: y\n", "[learned 12]", "- <id>: <verdict>"} {
		if !strings.Contains(s, want) {
			t.Errorf("section misses %q:\n%s", want, s)
		}
	}
}

func TestReadVerdicts(t *testing.T) {
	const text = "## Findings\n\n- 3: wrong\n\n## Not fixed\n\n```\n## Earlier notes\n- 4: wrong\n```\n\n## Earlier notes\n\n" +
		"- 1: used\n- **2**: Irrelevant (no locks here)\n* [3]: ok\n- 5: wrong\n- 6: maybe\n- 99: used\n- 7: irrelevant\n"
	n := Notes{Shown: []int64{7, 1, 2, 3, 4, 5, 6}}
	missing := n.ReadVerdicts(text, []Finding{{Learned: "7"}, {Learned: "98"}, {}})
	want := Notes{Shown: n.Shown, Used: []int64{1, 7}, OK: []int64{3}, Irrelevant: []int64{2}, Wrong: []int64{5}}
	if !reflect.DeepEqual(n, want) || !reflect.DeepEqual(missing, []int64{4, 6}) {
		t.Errorf("got %+v, missing %v", n, missing)
	}
}
