// Package lessons reads a folder of code-review lessons kept as Markdown, for
// agentbrain's one-time import. It never writes.
//
// The folder holds one file per topic plus Archive.md (retired lessons) and
// "Reviewer False Positives.md". A lesson is a block that starts with a
// "### <title>" line, followed by a tag line such as
//
//	#cr/concurrency #cr/database · some-repo · 2026-10-09 ^l937
//
// and bullets: "- **What went wrong:** …", "- **Avoid by:** …", and optional
// "Also seen", "Misled" and "Used" ones. A false-positive entry uses
// "#fp/<topic>" tags, a "^fp<N>" id and "Why it's wrong", "Tell" and "Seen"
// bullets. A block ends at the next heading outside a fenced code block.
package lessons

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Special file names inside the lessons folder.
const (
	ArchiveFile = "Archive.md"
	FPFile      = "Reviewer False Positives.md"
)

var (
	reLessonID = regexp.MustCompile(`\^(l\d+)[ \t]*$`)
	reFPID     = regexp.MustCompile(`\^(fp\d+)[ \t]*$`)
	reCRTag    = regexp.MustCompile(`#cr/([a-z0-9-]+)`)
	reFPTag    = regexp.MustCompile(`#fp/([a-z0-9-]+)`)
	reDate     = regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)
	reAlso     = regexp.MustCompile(`(?m)^- \*\*Also seen:\*\* .*?(\d{4}-\d{2}-\d{2})`)
)

func fieldRe(name string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^- \*\*` + regexp.QuoteMeta(name) + `:\*\* (\d+)[ \t]*\r?$`)
}

func bulletRe(name string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^- \*\*` + regexp.QuoteMeta(name) + `:\*\* (.*)$`)
}

var (
	reUsed   = fieldRe("Used")
	reMisled = fieldRe("Misled")
	reSeen   = fieldRe("Seen")
	reAvoid  = bulletRe("Avoid by")
	reWhat   = bulletRe("What went wrong")
	reAlsoTx = bulletRe("Also seen")
	reWhy    = bulletRe("Why it's wrong")
	reTell   = bulletRe("Tell")
)

// Lesson is one parsed lesson block.
type Lesson struct {
	File   string   `json:"file"`
	ID     string   `json:"id"`
	Title  string   `json:"title"`
	Topics []string `json:"topics"`
	Repo   string   `json:"repo"`
	Date   string   `json:"date"`
	Last   string   `json:"last_activity"`
	Used   int      `json:"used"`
	Misled int      `json:"misled"`
	Avoid  string   `json:"-"`
	What   string   `json:"-"`
	Also   []string `json:"-"`
}

// FalsePositive is one parsed reviewer false-positive entry.
type FalsePositive struct {
	ID     string
	Title  string
	Topics []string
	Repo   string
	Date   string
	Seen   int
	Why    string
	Tell   string
}

// Vault is the parsed lessons folder.
type Vault struct {
	Dir            string
	Lessons        []Lesson
	FalsePositives []FalsePositive
}

// splitBlocks splits a Markdown file into the text before the first "### "
// line and the blocks that each start with one. Concatenating the header and
// the blocks gives back the input exactly.
func splitBlocks(text string) (string, []string) {
	var starts []int
	lines(text, func(start int, line string, outside bool) bool {
		if outside && strings.HasPrefix(line, "### ") {
			starts = append(starts, start)
		}
		return true
	})
	if len(starts) == 0 {
		return text, nil
	}
	blocks := make([]string, len(starts))
	for k, s := range starts {
		end := len(text)
		if k+1 < len(starts) {
			end = starts[k+1]
		}
		blocks[k] = text[s:end]
	}
	return text[:starts[0]], blocks
}

// tagLine returns a block's second line (the tag line), or "".
func tagLine(block string) string {
	lines := strings.SplitN(block, "\n", 3)
	if len(lines) < 2 {
		return ""
	}
	return lines[1]
}

func titleOf(block string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.SplitN(block, "\n", 2)[0], "### "))
}

func metaRepo(tag string) string {
	parts := strings.Split(tag, "·")
	if len(parts) < 2 {
		return ""
	}
	return strings.TrimSpace(parts[1])
}

func metaDate(tag string) string {
	parts := strings.Split(tag, "·")
	if len(parts) < 3 {
		return ""
	}
	return reDate.FindString(parts[2])
}

func intField(re *regexp.Regexp, block string) int {
	locs := outsideMatches(block, re)
	if len(locs) == 0 {
		return 0
	}
	n, _ := strconv.Atoi(block[locs[0][2]:locs[0][3]])
	return n
}

func firstGroupOutside(re *regexp.Regexp, text string) string {
	locs := outsideMatches(text, re)
	if len(locs) == 0 || len(locs[0]) < 4 {
		return ""
	}
	return strings.TrimSpace(text[locs[0][2]:locs[0][3]])
}

func firstGroup(re *regexp.Regexp, s string) string {
	if m := re.FindStringSubmatch(s); m != nil {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func allGroups(re *regexp.Regexp, s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(s, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

func parseLesson(file, block string) Lesson {
	tag := tagLine(block)
	l := Lesson{
		File:   file,
		ID:     firstGroup(reLessonID, tag),
		Title:  titleOf(block),
		Topics: allGroups(reCRTag, tag),
		Repo:   metaRepo(tag),
		Used:   intField(reUsed, block),
		Misled: intField(reMisled, block),
		Avoid:  firstGroupOutside(reAvoid, block),
		What:   firstGroupOutside(reWhat, block),
	}
	for _, m := range outsideMatches(block, reAlsoTx) {
		l.Also = append(l.Also, strings.TrimSpace(block[m[2]:m[3]]))
	}
	l.Date = metaDate(tag)
	l.Last = l.Date
	if l.Date != "" {
		for _, m := range outsideMatches(block, reAlso) {
			date := block[m[2]:m[3]]
			if date > l.Last {
				l.Last = date
			}
		}
	}
	return l
}

func parseFP(block string) FalsePositive {
	tag := tagLine(block)
	return FalsePositive{
		ID:     firstGroup(reFPID, tag),
		Title:  titleOf(block),
		Topics: allGroups(reFPTag, tag),
		Repo:   metaRepo(tag),
		Date:   metaDate(tag),
		Seen:   intField(reSeen, block),
		Why:    firstGroupOutside(reWhy, block),
		Tell:   firstGroupOutside(reTell, block),
	}
}

// mdFiles lists the folder's .md files, sorted. A missing or unreadable folder
// is an error, never an empty vault.
func mdFiles(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("lessons folder: %w", err)
	}
	var out []string
	for _, e := range ents {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

// fenceRun returns a Markdown fence's marker, width and remaining text. Up to
// three leading spaces are allowed.
func fenceRun(line string) (byte, int, string, bool) {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	if i == len(line) || (line[i] != '`' && line[i] != '~') {
		return 0, 0, "", false
	}
	marker := line[i]
	j := i
	for j < len(line) && line[j] == marker {
		j++
	}
	if j-i < 3 {
		return 0, 0, "", false
	}
	return marker, j - i, line[j:], true
}

// lines calls fn for each line of text with its start offset and its text
// without the newline, and whether it is outside a fenced code block. A
// fence line itself counts as inside.
func lines(text string, fn func(start int, line string, outside bool) bool) {
	var fence byte
	var fenceWidth int
	for start := 0; start < len(text); {
		end := strings.IndexByte(text[start:], '\n')
		next := len(text)
		if end >= 0 {
			end += start
			next = end + 1
		} else {
			end = len(text)
		}
		line := text[start:end]
		marker, width, rest, isFence := fenceRun(line)
		if fence != 0 {
			if !fn(start, line, false) {
				return
			}
			if isFence && marker == fence && width >= fenceWidth && strings.Trim(rest, " \t\r") == "" {
				fence, fenceWidth = 0, 0
			}
		} else {
			isOpen := isFence && (marker != '`' || !strings.Contains(rest, "`"))
			if !fn(start, line, !isOpen) {
				return
			}
			if isOpen {
				fence, fenceWidth = marker, width
			}
		}
		start = next
	}
}

func outsideMatches(text string, re *regexp.Regexp) [][]int {
	var out [][]int
	lines(text, func(start int, line string, outside bool) bool {
		if !outside {
			return true
		}
		if m := re.FindStringSubmatchIndex(line); m != nil {
			for i := range m {
				if m[i] >= 0 {
					m[i] += start
				}
			}
			out = append(out, m)
		}
		return true
	})
	return out
}

// isSectionHeading reports a "# " or "## " heading line: one that ends the
// lesson before it.
func isSectionHeading(line string) bool {
	return strings.HasPrefix(line, "# ") || strings.HasPrefix(line, "## ")
}

// splitTail splits a block from splitBlocks into the lesson itself and a tail
// that starts at the first "# " or "## " heading after the title (in the Inbox,
// the heading of the next dated section). own + tail == block.
func splitTail(block string) (own, tail string) {
	cut := len(block)
	first := true
	lines(block, func(start int, line string, outside bool) bool {
		if first {
			first = false
			return true
		}
		if outside && isSectionHeading(line) {
			cut = start
			return false
		}
		return true
	})
	return block[:cut], block[cut:]
}

// Load parses every lesson (Archive.md included, marked by File) and every
// false-positive entry with an id. A folder with no lessons is an error: it
// almost always means the wrong folder.
func Load(dir string) (*Vault, error) {
	files, err := mdFiles(dir)
	if err != nil {
		return nil, err
	}
	v := &Vault{Dir: dir}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			return nil, err
		}
		_, blocks := splitBlocks(string(b))
		for _, blk := range blocks {
			own, _ := splitTail(blk)
			if f == FPFile {
				if fp := parseFP(own); fp.ID != "" { // the header's format example has no id
					v.FalsePositives = append(v.FalsePositives, fp)
				}
				continue
			}
			if l := parseLesson(f, own); l.ID != "" {
				v.Lessons = append(v.Lessons, l)
			}
		}
	}
	if len(v.Lessons) == 0 {
		return nil, fmt.Errorf("no lessons (### blocks with a ^l<N> id) in %s", dir)
	}
	return v, nil
}
