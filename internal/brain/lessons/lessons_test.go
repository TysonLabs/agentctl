package lessons

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fxConcurrency = `# Concurrency

Lessons about concurrency.

### Hold the lock across the check and the write
#cr/concurrency · alpha · 2026-06-01 ^l1

- **What went wrong:** the check ran outside the lock.
- **Avoid by:** take the lock before the check.
- **Used:** 3

### Old and never used
#cr/concurrency #cr/database · beta · 2026-01-10 ^l2

- **Avoid by:** old habit.
- **Used:** 0

### Old but seen again recently
#cr/concurrency · beta · 2026-01-10 ^l3

- **Avoid by:** revived habit.
- **Also seen:** 2026-06-20, beta (#9): it happened again.
- **Used:** 0

### Misleads more than it helps
#cr/concurrency · alpha · 2026-06-02 ^l4

- **Avoid by:** a bad rule.
- **Misled:** 2
- **Used:** 1

### Linked from principles, old, unused
#cr/concurrency · gamma · 2026-01-01 ^l5

- **Avoid by:** linked habit.
- **Used:** 0
`

const fxMedia = `# Media

### Same score, repo match wins
#cr/media · alpha · 2026-05-01 ^l6

- **Avoid by:** media habit A.
- **Used:** 1

### Same score, newer but other repo
#cr/media · beta · 2026-06-30 ^l7

- **Avoid by:** media habit B.
- **Used:** 1
`

const fxInbox = `# Inbox

Next free id: l10

## 2026-06-30, alpha (#1)

### Fresh inbox lesson
#cr/concurrency · alpha · 2026-06-30 ^l8

- **Avoid by:** fresh habit.
- **Used:** 0
- **Also seen:** 2026-07-01, alpha (#2): again.
`

const fxArchive = `# Archived Lessons

### Archived lesson
#cr/concurrency · alpha · 2026-01-01 ^l9

- **Avoid by:** archived habit.
- **Used:** 9
- **Retired:** 2026-05-01 from Concurrency (never used)
`

const fxFP = "# Reviewer False Positives\n\nFormat:\n\n```\n### <mistake>\n#fp/<topic> · <repos> · <date> · <reviewer> ^fp<id>\n- **Seen:** <n>\n```\n\n" +
	`### Reports an impossible race
#fp/concurrency · alpha · 2026-06-01 · codex ^fp1
- **Claim:** a race.
- **Why it's wrong:** the order makes it impossible.
- **Tell:** write the step order.
- **Seen:** 2

### Cites a stale rule
#fp/process · beta · 2026-06-01 · coderabbit ^fp2
- **Why it's wrong:** stale context.
- **Tell:** check the head.
- **Seen:** 5

### Media only
#fp/media · beta · 2026-06-01 · codex ^fp3
- **Why it's wrong:** never emitted.
- **Tell:** find the producer.
- **Seen:** 9
`

// vault writes the fixture and returns the lessons dir.
func vault(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "Lessons")
	files := map[string]string{
		"Concurrency.md": fxConcurrency, "Media.md": fxMedia, "Inbox.md": fxInbox,
		ArchiveFile: fxArchive, FPFile: fxFP,
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for n, c := range files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestSplitBlocksRoundTrip(t *testing.T) {
	for _, in := range []string{"", "no headings\n", "### first\nbody", "head\n\n### a\nx\n\n### b\ny", fxConcurrency, fxFP, "a\n####not\n### b\n"} {
		h, blocks := splitBlocks(in)
		if got := h + strings.Join(blocks, ""); got != in {
			t.Errorf("round trip changed input %q -> %q", in, got)
		}
		for _, b := range blocks {
			if !strings.HasPrefix(b, "### ") {
				t.Errorf("block %q does not start with ###", b)
			}
		}
	}
}

func TestLoad(t *testing.T) {
	dir := vault(t)
	v, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Lessons) != 9 {
		t.Fatalf("lessons = %d, want 9", len(v.Lessons))
	}
	if len(v.FalsePositives) != 3 {
		t.Errorf("false positives = %d, want 3 (the format example has no id)", len(v.FalsePositives))
	}
	by := map[string]Lesson{}
	for _, l := range v.Lessons {
		by[l.ID] = l
	}
	if l := by["l3"]; l.Last != "2026-06-20" || l.Date != "2026-01-10" {
		t.Errorf("l3 dates = %q/%q, want Also seen to extend last activity", l.Date, l.Last)
	}
	if l := by["l4"]; l.Misled != 2 || l.Used != 1 || l.Repo != "alpha" {
		t.Errorf("l4 = %+v", l)
	}
	if l := by["l2"]; strings.Join(l.Topics, ",") != "concurrency,database" {
		t.Errorf("l2 topics = %v", l.Topics)
	}
	if by["l8"].File != "Inbox.md" || by["l9"].File != ArchiveFile {
		t.Errorf("files: l8=%s l9=%s", by["l8"].File, by["l9"].File)
	}
	if f := v.FalsePositives[0]; f.Date != "2026-06-01" || f.Seen != 2 || f.Tell != "write the step order." {
		t.Errorf("fp1 = %+v", f)
	}
}

func TestLoadFailsClosed(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("missing folder must be an error")
	}
	empty := t.TempDir()
	os.WriteFile(filepath.Join(empty, "Notes.md"), []byte("# nothing here\n"), 0o644)
	if _, err := Load(empty); err == nil || !strings.Contains(err.Error(), "no lessons") {
		t.Errorf("folder without lessons: err = %v", err)
	}
}
