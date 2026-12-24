package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/TysonLabs/agentctl/internal/configpath"
	"github.com/TysonLabs/agentctl/internal/flow/ship"
)

const shipUsage = `agentflow ship verify <service.env> --sha REV [flags]
agentflow ship announce <service.env> --verified FILE --title TEXT --body-file FILE [flags]

verify:

Wait until a deployed service runs REV, read through agentctl's /agent/version.

  --sha REV          commit to expect: a hex SHA (7+ chars) or any git rev
                     (origin/main, HEAD, a tag), resolved in --repo
  --repo DIR         git checkout used to resolve REV (default: current dir);
                     required explicitly with --contains
  --timeout DUR      give up after DUR (default 40m)
  --interval DUR     delay between checks (default 30s)
  --once             check once and exit (0 deployed, 2 not yet)
  --contains         also accept a running descendant of REV; use only for
                     forward deploys, not when verifying a rollback
  --format json|text JSON (default) or a text summary; ship announce
                     --verified needs the JSON, so save that, not the text

A short SHA matches a full one. Transient fetch failures while the service
restarts are retried; a version with no recognizable commit fails at once.

Output: a JSON result on stdout. Exit codes: 0 deployed · 1 usage/agentctl
error · 2 not deployed (--once) · 3 version unreadable · 124 timeout
· 130 interrupted.

announce: post a verified deploy to the service's Slack channel, once per
service.env and commit. The channel is an incoming webhook, set up once with
agentcfg (a person runs it; it keeps the webhook in the Keychain). Add the
service first, then copy the webhook URL and run:

  pbpaste | agentcfg announce myservice --channel "#myservice-releases" --webhook

  [myservice.announce]
  webhook_ref = "keychain:myservice.announce"  # or, legacy, webhook = "https://hooks.slack.com/..."
  channel     = "#myservice-releases"          # label for output
  envs        = ["prod"]                       # default ["prod"]

  --verified FILE    the JSON from ship verify for this deploy (required);
                     it must say deployed, for this service, within --max-age
  --title TEXT       one line, plain text
  --body-file FILE   plain language: what changed and how to test it
  --pr-url URL       optional https://github.com/<owner>/<repo>/pull/<n>
  --max-age DUR      how old the verify may be (default 1h)
  --dry-run          print the Slack payload, post nothing
  --force            post again although this commit was announced
  --config PATH      services.toml (default: $AGENTCTL_CONFIG, then
                     ~/.config/agentctl/services.toml)
  --format json|text JSON result (default) or a text summary

The body is scrubbed of secrets and Slack mentions. Exit codes: 0 posted
(or dry run) · 1 usage error · 2 refused (no proof, env not enabled, bad
config) · 3 already announced · 4 Slack error · 130 interrupted.
`

var announceExitCodes = map[ship.AnnounceStatus]int{
	ship.AnnouncePosted:     0,
	ship.AnnounceDryRun:     0,
	ship.AnnounceRefused:    2,
	ship.AnnounceAlready:    3,
	ship.AnnounceSlackError: 4,
}

var shipExitCodes = map[ship.Status]int{
	ship.StatusDeployed:    0,
	ship.StatusAgentctl:    1,
	ship.StatusNotDeployed: 2,
	ship.StatusUnreadable:  3,
	ship.StatusTimeout:     124,
	ship.StatusInterrupted: 130,
}

func runShip(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		fmt.Fprint(stdout, shipUsage)
		return 0
	}
	if args[0] == "announce" {
		return runAnnounce(ctx, args[1:], stdout, stderr)
	}
	if args[0] != "verify" {
		fmt.Fprintf(stderr, "agentflow ship: unknown subcommand %q\n\n%s", args[0], shipUsage)
		return 1
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "agentflow ship verify: "+format+"\n", a...)
		return 1
	}
	fs := flag.NewFlagSet("agentflow ship verify", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var (
		rev string
		o   ship.Options
	)
	fs.StringVar(&rev, "sha", "", "")
	fs.StringVar(&o.Repo, "repo", "", "")
	fs.DurationVar(&o.Timeout, "timeout", 40*time.Minute, "")
	fs.DurationVar(&o.Interval, "interval", 30*time.Second, "")
	fs.BoolVar(&o.Once, "once", false, "")
	fs.BoolVar(&o.Contains, "contains", false, "")
	format := formatFlag(fs)
	pos, err := parseInterleaved(fs, args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, shipUsage)
			return 0
		}
		return fail("%v (see: agentflow ship --help)", err)
	}
	if len(pos) != 1 {
		return fail("want exactly one service.env (e.g. recursivecx.prod), got %d", len(pos))
	}
	o.Service = pos[0]
	if rev == "" {
		return fail("--sha is required")
	}
	if o.Timeout <= 0 || o.Interval <= 0 {
		return fail("--timeout and --interval must be positive")
	}

	repoGiven := o.Repo != ""
	if !repoGiven {
		o.Repo, _ = os.Getwd()
	}
	inRepo := gitWorkTree(ctx, o.Repo)
	if repoGiven && !inRepo {
		return fail("--repo %s is not a git work tree", o.Repo)
	}
	if !inRepo {
		o.Repo = "" // no ancestry check outside a checkout
	}
	if o.Contains && (!repoGiven || !inRepo) {
		return fail("--contains needs an explicit git checkout (use --repo DIR)")
	}
	if ship.IsHexSHA(rev) {
		// A hex SHA is compared as text. It is expanded when this clone knows
		// it, but a merge not fetched yet, or a SHA from another service's
		// repo, must not turn into an error or a false timeout.
		o.Expected = strings.ToLower(rev)
		if inRepo {
			if full, err := resolveCommit(ctx, o.Repo, rev); err == nil {
				o.Expected = full
			}
		}
	} else {
		if !inRepo {
			return fail("--sha %q is not a hex SHA and there is no git checkout to resolve it (use --repo)", rev)
		}
		out, err := resolveCommit(ctx, o.Repo, rev)
		if err != nil {
			return fail("cannot resolve --sha %q in %s", rev, o.Repo)
		}
		o.Expected = out
	}

	bin, err := agentctlBin()
	if err != nil {
		return fail("%v", err)
	}
	o.Fetch = ship.AgentctlFetch(bin, 20*time.Second)

	res := ship.Verify(ctx, o)
	out, _ := json.MarshalIndent(res, "", "  ")
	code, ok := shipExitCodes[res.Status]
	if !ok {
		code = 1
	}
	emit(stdout, *format, append(out, '\n'), func() string { return verifyText(res, code) })
	if !ok {
		fmt.Fprintf(stderr, "agentflow ship verify: unknown result status %q\n", res.Status)
		return code
	}
	if code != 0 {
		fmt.Fprintf(stderr, "agentflow ship verify: %s: %s\n", res.Status, res.Error)
	}
	return code
}

func runAnnounce(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "agentflow ship announce: "+format+"\n", a...)
		return 1
	}
	fs := flag.NewFlagSet("agentflow ship announce", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var (
		verified, bodyFile, config string
		o                          ship.AnnounceOptions
	)
	fs.StringVar(&verified, "verified", "", "")
	fs.StringVar(&o.Title, "title", "", "")
	fs.StringVar(&bodyFile, "body-file", "", "")
	fs.StringVar(&o.PRURL, "pr-url", "", "")
	fs.DurationVar(&o.MaxAge, "max-age", time.Hour, "")
	fs.BoolVar(&o.DryRun, "dry-run", false, "")
	fs.BoolVar(&o.Force, "force", false, "")
	fs.StringVar(&config, "config", "", "")
	format := formatFlag(fs)
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, shipUsage)
			return 0
		}
		return fail("%v (see: agentflow ship --help)", err)
	}
	if len(pos) != 1 {
		return fail("want exactly one service.env (e.g. recursivecx.prod), got %d", len(pos))
	}
	o.Service = pos[0]
	if verified == "" || o.Title == "" || bodyFile == "" {
		return fail("--verified, --title and --body-file are required")
	}
	if o.MaxAge <= 0 {
		return fail("--max-age must be positive")
	}
	pb, err := os.ReadFile(verified)
	if err != nil {
		return fail("reading --verified: %v", err)
	}
	if err := json.Unmarshal(pb, &o.Proof); err != nil {
		return fail("--verified %s is not ship verify JSON: %v", verified, err)
	}
	body, err := os.ReadFile(bodyFile)
	if err != nil {
		return fail("reading --body-file: %v", err)
	}
	o.Body = string(body)
	o.ConfigPath = configpath.Resolve(config)
	o.StatePath = ship.DefaultStatePath()
	o.Post = ship.SlackPost(15 * time.Second)

	res := ship.Announce(ctx, o)
	if ctx.Err() != nil && res.Status == ship.AnnounceSlackError {
		res.Error = "interrupted"
	}
	out, _ := json.MarshalIndent(res, "", "  ")
	interrupted := ctx.Err() != nil && res.Status == ship.AnnounceSlackError
	code, ok := announceExitCodes[res.Status]
	switch {
	case interrupted:
		code = 130
	case !ok:
		code = 1
	}
	emit(stdout, *format, append(out, '\n'), func() string { return announceText(res, code) })
	if interrupted {
		return code
	}
	if !ok {
		fmt.Fprintf(stderr, "agentflow ship announce: unknown result status %q\n", res.Status)
		return code
	}
	if res.Error != "" {
		fmt.Fprintf(stderr, "agentflow ship announce: %s: %s\n", res.Status, res.Error)
	}
	return code
}

// parseInterleaved parses flags that may come before or after positionals
// (`ship verify svc.env --sha X` and `ship verify --sha X svc.env`).
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var afterDash []string
	wantValue := false
	for i, arg := range args {
		if wantValue {
			wantValue = false
			continue
		}
		if arg == "--" {
			afterDash = args[i+1:]
			args = args[:i]
			break
		}
		name := strings.TrimPrefix(arg, "-")
		name = strings.TrimPrefix(name, "-")
		if name == arg || name == "" || strings.Contains(name, "=") {
			continue
		}
		f := fs.Lookup(name)
		if f == nil {
			continue // fs.Parse will report the unknown flag
		}
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !b.IsBoolFlag() {
			wantValue = true
		}
	}
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return append(pos, afterDash...), nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

// agentctlBin finds agentctl: $AGENTCTL, then PATH, then ~/bin.
func agentctlBin() (string, error) {
	if b := os.Getenv("AGENTCTL"); b != "" {
		return b, nil
	}
	if b, err := exec.LookPath("agentctl"); err == nil {
		return b, nil
	}
	if home, err := os.UserHomeDir(); err == nil {
		b := filepath.Join(home, "bin", "agentctl")
		if fi, err := os.Stat(b); err == nil && !fi.IsDir() {
			return b, nil
		}
	}
	return "", errors.New("agentctl not found: put it on PATH or set AGENTCTL")
}

func gitWorkTree(ctx context.Context, dir string) bool {
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--is-inside-work-tree").Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

func resolveCommit(ctx context.Context, repo, rev string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "-C", repo, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}").Output()
	return strings.ToLower(strings.TrimSpace(string(out))), err
}
