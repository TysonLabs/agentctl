package brain

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// RefusedError is a request that breaks a rule of the store.
type RefusedError struct{ Reason string }

func (e *RefusedError) Error() string { return "refused: " + e.Reason }

func refuse(format string, args ...any) error { return &RefusedError{fmt.Sprintf(format, args...)} }

const (
	maxTitle = 200
	maxText  = 2000
)

var private = []struct {
	what string
	re   *regexp.Regexp
}{
	{"a private key", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY`)},
	{"an access token", regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b|\bgh[pousr]_[A-Za-z0-9]{20,}|\bgithub_pat_\w{20,}|\bxox[a-z]-[\w-]{10,}|\bsk-[\w-]{20,}|\bAIza[\w-]{30,}`)},
	{"a JSON web token", regexp.MustCompile(`\beyJ[\w-]{8,}\.eyJ[\w-]{8,}`)},
	{"a Slack webhook", regexp.MustCompile(`hooks\.slack\.com/(?:services|workflows)/\w`)},
	{"a password in a URL", regexp.MustCompile(`\b[a-z][a-z0-9+.-]*://[^\s/:@\[]+:[^\s/@<>${}*]{3,}@`)},
	{"a social security number", regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`)},
}

var (
	assigned = regexp.MustCompile(`(?i)(?:passw(?:or)?d|secret|token|api[_-]?key)["']?\s*[:=]\s*["']?([^\s"'` + "`" + `,;)]{12,})`)
	digits   = regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`)
	email    = regexp.MustCompile(`\b[\w.+-]+@[\w-]+(?:\.[\w-]+)*\.[A-Za-z]{2,}\b`)
	// Addresses reserved for documentation, and git's ssh user.
	harmlessMail = regexp.MustCompile(`(?i)@(?:[\w-]+\.)*example\.(?:com|org|net)$|^(?:git|noreply)@`)
)

// checkText refuses text that must not be stored. The error names the kind of
// problem and never repeats the text.
func checkText(name, text string, limit int) error {
	if limit > 0 && len(text) > limit {
		return refuse("%s has %d bytes; the limit is %d. Keep the one point that helps the next agent", name, len(text), limit)
	}
	if !utf8.ValidString(text) {
		return refuse("%s is not valid UTF-8", name)
	}
	for _, r := range text {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return refuse("%s holds a control character", name)
		}
	}
	for _, p := range private {
		if p.re.MatchString(text) {
			return refuse("%s looks like it holds %s. Describe it without the value", name, p.what)
		}
	}
	for _, addr := range email.FindAllString(text, -1) {
		if !harmlessMail.MatchString(addr) {
			return refuse("%s looks like it holds an email address. Describe it without the value", name)
		}
	}
	for _, m := range assigned.FindAllStringSubmatch(text, -1) {
		if strings.ContainsFunc(m[1], unicode.IsDigit) && strings.ContainsFunc(m[1], unicode.IsLetter) && !strings.ContainsAny(m[1], "$<{(") {
			return refuse("%s looks like it holds a secret value. Describe it without the value", name)
		}
	}
	for _, m := range digits.FindAllString(text, -1) {
		if luhn(m) {
			return refuse("%s looks like it holds a card number", name)
		}
	}
	return nil
}

func luhn(s string) bool {
	sum, double, first := 0, false, byte(0)
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] < '0' || s[i] > '9' {
			continue
		}
		d := int(s[i] - '0')
		first = s[i]
		if double {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0 && first >= '2' && first <= '6' // the card networks' first digits
}

var (
	reCommit = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	rePR     = regexp.MustCompile(`^#?0*[1-9]\d*$`)
	reRepo   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	reTopic  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
)

func checkRepo(repo string) error {
	if !reRepo.MatchString(repo) {
		return refuse("a repository is its short name, such as agentctl")
	}
	return checkText("the repository", repo, 0)
}

// ParseEvidence reads TYPE:REF.
func ParseEvidence(spec string) (Evidence, error) {
	typ, ref, _ := strings.Cut(spec, ":")
	ev := Evidence{Type: typ, Ref: ref}
	switch typ {
	case "commit":
		if !reCommit.MatchString(ref) {
			return ev, refuse("evidence commit:SHA needs 7 to 40 hex digits")
		}
	case "pr":
		if !rePR.MatchString(ref) {
			return ev, refuse("evidence pr:N needs a pull request number")
		}
		ev.Ref = "#" + strings.TrimPrefix(ref, "#")
	case "command":
		if strings.TrimSpace(ref) == "" {
			return ev, refuse("evidence command:CMD needs the command that failed")
		}
	case "correction":
		if ref != "" {
			return ev, refuse("evidence correction takes no value; put the person's correction in --note")
		}
	default:
		return ev, refuse("evidence must be commit:SHA, pr:N, command:CMD or correction")
	}
	return ev, nil
}

func checkEvidence(ev Evidence) error {
	if (ev.Type == "command" || ev.Type == "correction") && strings.TrimSpace(ev.Note) == "" {
		return refuse("%s evidence needs --note: what fixed the command, or what the person corrected", ev.Type)
	}
	if err := checkText("the evidence", ev.Ref, 500); err != nil {
		return err
	}
	return checkText("the note", ev.Note, 500)
}
