package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// The golden transcripts in testdata/golden hold what every command prints today:
// the command line, the exit code, stdout and stderr, in text and with --json, for
// the successes and for the errors a person or a script can cause. They were
// recorded from the commands as they were before they moved behind the backend
// interface, and they are the proof that the move changed nothing a caller can
// see. A golden is not edited by hand: a change of output that is wanted
// re-records it with recordGoldens, and shows in the diff.
//
// What differs from run to run is replaced before the comparison (normalizer): IDs,
// content hashes, idempotency keys and token secrets by a number in order of first
// appearance, so that an ID that appears twice still appears twice and a key on
// stderr still equals the key in the document; times and dates by a word.

// recordGoldens makes the golden tests write their files instead of comparing with
// them. It is changed by hand, for one run, and back.
const recordGoldens = false

const goldenIssuer = "https://issuer.example"

var (
	reTime    = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})`)
	reSecret  = regexp.MustCompile(`chv_[a-z0-9]+_[a-z0-9]+`)
	reUUID    = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	reHash    = regexp.MustCompile(`(?i)\b[0-9a-f]{64}\b`)
	reDate    = regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)
	reVersion = regexp.MustCompile(`server_version=.*\)`) // the whole version of `doctor`, with the build a distribution adds, up to the last ")" of the line
	reAddr    = regexp.MustCompile(`127\.0\.0\.1:\d+`)
)

// reStatusLine matches the name of a migration at the start of a line of
// `migrate status`.
var reStatusLine = regexp.MustCompile(`^(applied|pending)  \S+`)

// normalizer replaces the values that differ between two runs of the same commands.
type normalizer struct {
	tmp         string // a temporary directory whose name differs per run
	ids, hashes map[string]string
}

func newNormalizer(tmp string) *normalizer {
	return &normalizer{tmp: tmp, ids: map[string]string{}, hashes: map[string]string{}}
}

func (n *normalizer) number(seen map[string]string, word, value string) string {
	value = strings.ToLower(value)
	if p, ok := seen[value]; ok {
		return p
	}
	p := fmt.Sprintf("<%s:%d>", word, len(seen)+1)
	seen[value] = p
	return p
}

func (n *normalizer) apply(s string) string {
	if n.tmp != "" {
		s = strings.ReplaceAll(s, n.tmp, "<tmp>")
	}
	s = reTime.ReplaceAllString(s, "<time>") // the zone goes too: it is the machine's, not the command's
	s = reAddr.ReplaceAllString(s, "<addr>")
	s = reSecret.ReplaceAllString(s, "<secret>")
	s = reUUID.ReplaceAllStringFunc(s, func(m string) string { return n.number(n.ids, "id", m) })
	s = reHash.ReplaceAllStringFunc(s, func(m string) string { return n.number(n.hashes, "hash", m) })
	s = reDate.ReplaceAllString(s, "<date>")
	return reVersion.ReplaceAllString(s, "server_version=<version>)")
}

// collapseMigrationStatus is the output of `migrate status` with the name and the
// time of each migration replaced and equal lines collapsed, so that the number of
// migrations and the seconds in which they were applied (all in one on a fresh
// database, one by one on a database that has had them for a while) change nothing.
func collapseMigrationStatus(stdout string) string {
	var lines []string
	for _, l := range strings.SplitAfter(stdout, "\n") {
		l = reTime.ReplaceAllString(reStatusLine.ReplaceAllString(l, "$1  <migration>"), "<time>")
		if len(lines) == 0 || lines[len(lines)-1] != l {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines, "")
}

// visible writes s so that a character a terminal acts on or cannot show is
// spelled out, and so is a byte that is not UTF-8; a newline and a tab stay.
func visible(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t' || r == ' ':
			b.WriteRune(r)
		case r == unicode.ReplacementChar:
			b.WriteString(`�`)
		case !unicode.IsPrint(r) && r <= 0xFFFF:
			fmt.Fprintf(&b, `\u%04X`, r)
		case !unicode.IsPrint(r):
			fmt.Fprintf(&b, `\U%08X`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// quoted writes the arguments as a shell would need them.
func quoted(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = a
		if a == "" || strings.ContainsFunc(a, func(r rune) bool {
			return !(unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("-_./:=,@+", r))
		}) {
			out[i] = strconv.Quote(a)
		}
	}
	return strings.Join(out, " ")
}

// block is the transcript of one command: its name, the command line, the exit code
// and both streams, normalized.
func (n *normalizer) block(name string, args []string, r cliResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== %s ===\n$ cohivela %s\nexit: %d\n", name, visible(n.apply(quoted(args))), r.code)
	// The help text follows every usage error on stderr; the blocks of the help
	// commands hold it whole, on stdout, once each, so here it is a word.
	stderr := strings.ReplaceAll(r.stderr, Usage, "<usage>\n")
	for _, s := range []struct{ name, content string }{{"stdout", r.stdout}, {"stderr", stderr}} {
		fmt.Fprintf(&b, "--- %s\n", s.name)
		switch {
		case s.content == "":
			b.WriteString("(empty)\n")
		case strings.HasSuffix(s.content, "\n"):
			b.WriteString(visible(n.apply(s.content)))
		default:
			b.WriteString(visible(n.apply(s.content)) + "\n(no newline at end)\n")
		}
	}
	return b.String()
}

// cliResult is one command's exit code and streams.
type cliResult struct {
	code           int
	stdout, stderr string
}

// runCLI runs one command line, with a deadline of its own (TEST-GEN-09). A command
// that looks for a stored login looks in a directory of the test's own, which is
// empty: no test reads the person's configuration directory (TEST-NEG-10).
func runCLI(t testing.TB, cfg config.Config, args ...string) cliResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	dir := t.TempDir()
	code := RunWith(postgrestest.Context(t), cfg, args, &stdout, &stderr, Deps{ConfigDir: func() (string, error) { return dir, nil }})
	return cliResult{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// splitBlocks cuts a transcript into its blocks.
func splitBlocks(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, "\n=== ")
	for i := 1; i < len(parts); i++ {
		parts[i] = "=== " + parts[i]
	}
	return parts
}

// blockName is the name in the first line of a block.
func blockName(block string) string {
	first, _, _ := strings.Cut(block, "\n")
	return strings.TrimSuffix(strings.TrimPrefix(first, "=== "), " ===")
}

// checkGolden compares the blocks with testdata/golden/file, block by block so that
// a failure names the command, or records them.
func checkGolden(t *testing.T, file string, blocks []string) {
	t.Helper()
	path := filepath.Join("testdata", "golden", file)
	got := strings.Join(blocks, "\n")
	if recordGoldens {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatalf("record %s: %v", path, err)
		}
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v (record it from the code that is right, with recordGoldens)", path, err)
	}
	have, want := splitBlocks(got), splitBlocks(string(raw))
	for i := range max(len(have), len(want)) {
		switch {
		case i >= len(have):
			t.Errorf("%s: missing block %q", file, blockName(want[i]))
		case i >= len(want):
			t.Errorf("%s: unexpected block %q", file, blockName(have[i]))
		case have[i] != want[i]:
			t.Errorf("%s: block %q differs\n--- got\n%s\n--- want\n%s", file, blockName(want[i]), have[i], want[i])
		}
	}
}

// goldenCase is a command line that fails, or stops at the database, before it
// touches one. scoped puts --workspace and --as before the arguments, so that the
// actor rule does not answer first.
type goldenCase struct {
	name   string
	scoped bool
	args   []string
}

var (
	hash64   = strings.Repeat("ab", 32)
	uuidLike = "01890000-0000-7000-8000-00000000000a"
)

// noDatabaseCases are the lines whose outcome is decided before a database is
// opened, or by its URL being unset: usage, flags, the numbers, IDs and hashes the
// CLI reads itself, and the order in which it checks them. A case marked "reaches
// the database" passes every check up to it, and ends with the missing URL.
var noDatabaseCases = []goldenCase{
	{"no command", false, nil},
	{"help word", false, []string{"help"}},
	{"help flag", false, []string{"--help"}},
	{"short help flag", false, []string{"-h"}},
	{"unknown command", false, []string{"frobnicate"}},
	{"unknown verb", false, []string{"decision", "frobnicate"}},
	{"noun without a verb", false, []string{"decision"}},
	{"unknown command with html characters", false, []string{"<a&b>"}},
	{"unknown command with a newline", false, []string{"a\nb"}},
	{"task subject without a verb", false, []string{"task", "subject"}},
	{"task subject with another verb", false, []string{"task", "subject", "remove", "x", "y"}},
	{"json given a value", false, []string{"--json=1", "principal", "list"}},
	{"as without a value", false, []string{"principal", "list", "--as"}},
	{"workspace without a value", false, []string{"principal", "list", "--workspace"}},
	{"idempotency key without a value", false, []string{"principal", "list", "--idempotency-key"}},
	{"no workspace and no actor", false, []string{"principal", "list"}},
	{"no workspace", false, []string{"--as", "a", "principal", "list"}},
	{"no actor", false, []string{"--workspace", "w", "principal", "list"}},
	{"flag errors come before the actor rule", false, []string{"task", "show", "not-a-uuid"}},
	{"global flags may follow the command", false, []string{"principal", "list", "--workspace", "w", "--as", "a"}},

	{"doctor with an argument", false, []string{"doctor", "x"}},
	{"doctor without a database url", false, []string{"doctor"}},
	{"migrate without an argument", false, []string{"migrate"}},
	{"migrate with an unknown argument", false, []string{"migrate", "sideways"}},
	{"migrate up without an owner url", false, []string{"migrate", "up"}},
	{"migrate status without an owner url", false, []string{"migrate", "status"}},
	{"serve with an argument", false, []string{"serve", "x"}},
	{"serve without settings", false, []string{"serve"}},

	{"workspace create without a slug", false, []string{"workspace", "create", "--name", "N", "--first-human", "h"}},
	{"workspace create with two slugs", false, []string{"workspace", "create", "a", "b", "--name", "N", "--first-human", "h"}},
	{"workspace create without a name", false, []string{"workspace", "create", "s", "--first-human", "h"}},
	{"workspace create without a first human", false, []string{"workspace", "create", "s", "--name", "N"}},
	{"workspace create with an issuer and no subject", false, []string{"workspace", "create", "s", "--name", "N", "--first-human", "h", "--first-human-issuer", goldenIssuer}},
	{"workspace create with a subject and no issuer", false, []string{"workspace", "create", "s", "--name", "N", "--first-human", "h", "--first-human-subject", "sub"}},
	{"workspace create with another issuer", false, []string{"workspace", "create", "s", "--name", "N", "--first-human", "h", "--first-human-issuer", "https://other.example", "--first-human-subject", "sub"}},
	{"workspace create reaches the database", false, []string{"workspace", "create", "s", "--name", "N", "--first-human", "h", "--first-human-issuer", goldenIssuer, "--first-human-subject", "sub"}},

	{"principal add without a handle", true, []string{"principal", "add", "--kind", "agent"}},
	{"principal add with two handles", true, []string{"principal", "add", "a", "b", "--kind", "agent"}},
	{"principal add without a kind", true, []string{"principal", "add", "a"}},
	{"principal add with an unknown flag", true, []string{"principal", "add", "a", "--kind", "agent", "--nope"}},
	{"principal add reaches the database", true, []string{"principal", "add", "a", "--kind", "agent", "--name", "A"}},
	{"principal list with an argument", true, []string{"principal", "list", "x"}},
	{"principal list reaches the database", true, []string{"principal", "list"}},
	{"principal disable without a handle", true, []string{"principal", "disable", "--reason", "r"}},
	{"principal disable without a reason", true, []string{"principal", "disable", "a"}},
	{"principal disable reaches the database", true, []string{"principal", "disable", "a", "--reason", "r"}},

	{"identity link without an issuer", true, []string{"identity", "link", "a", "--subject", "s"}},
	{"identity link without a subject", true, []string{"identity", "link", "a", "--issuer", goldenIssuer}},
	{"identity link without a handle", true, []string{"identity", "link", "--issuer", goldenIssuer, "--subject", "s"}},
	{"identity link reaches the database", true, []string{"identity", "link", "a", "--issuer", goldenIssuer, "--subject", "s"}},

	{"token issue without a label", true, []string{"token", "issue", "a"}},
	{"token issue without a holder", true, []string{"token", "issue", "--label", "l"}},
	{"token issue over 365 days", true, []string{"token", "issue", "a", "--label", "l", "--expires-in", "366d"}},
	{"token issue with a huge day count", true, []string{"token", "issue", "a", "--label", "l", "--expires-in", "9223372036854775807d"}},
	{"token issue with zero days", true, []string{"token", "issue", "a", "--label", "l", "--expires-in", "0d"}},
	{"token issue with a negative lifetime", true, []string{"token", "issue", "a", "--label", "l", "--expires-in", "-1d"}},
	{"token issue with a lifetime that is no duration", true, []string{"token", "issue", "a", "--label", "l", "--expires-in", "soon"}},
	{"token issue with an empty lifetime reaches the database", true, []string{"token", "issue", "a", "--label", "l", "--expires-in", ""}},
	{"token issue with hours reaches the database", true, []string{"token", "issue", "a", "--label", "l", "--expires-in", "720h"}},
	{"token issue checks the label before the lifetime", true, []string{"token", "issue", "a", "--expires-in", "soon"}},
	{"token list with an argument", true, []string{"token", "list", "x"}},
	{"token list reaches the database", true, []string{"token", "list"}},
	{"token revoke without an ID", true, []string{"token", "revoke"}},
	{"token revoke with an ID that is no UUID", true, []string{"token", "revoke", "not-a-uuid"}},
	{"token revoke with an upper case UUID reaches the database", true, []string{"token", "revoke", strings.ToUpper(uuidLike)}},
	{"token revoke with a braced UUID reaches the database", true, []string{"token", "revoke", "{" + uuidLike + "}"}},
	{"token revoke with a urn UUID reaches the database", true, []string{"token", "revoke", "urn:uuid:" + uuidLike}},
	{"token revoke with a UUID without hyphens reaches the database", true, []string{"token", "revoke", strings.ReplaceAll(uuidLike, "-", "")}},

	{"task create without anything", true, []string{"task", "create"}},
	{"task create without a title", true, []string{"task", "create", "--objective", "o", "--owner", "h"}},
	{"task create without an owner", true, []string{"task", "create", "--title", "t", "--objective", "o"}},
	{"task create with an argument", true, []string{"task", "create", "x", "--title", "t", "--objective", "o", "--owner", "h"}},
	{"task create reaches the database", true, []string{"task", "create", "--title", "t", "--objective", "o", "--owner", "h", "--assignee", "g", "--kind", "research"}},
	{"task show without an ID", true, []string{"task", "show"}},
	{"task show with an ID that is no UUID", true, []string{"task", "show", "not-a-uuid"}},
	{"task show reaches the database", true, []string{"task", "show", uuidLike}},
	{"task move without anything", true, []string{"task", "move"}},
	{"task move without an expected revision", true, []string{"task", "move", uuidLike, "ready"}},
	{"task move with an ID that is no UUID", true, []string{"task", "move", "not-a-uuid", "ready", "--expected-revision", "1"}},
	{"task move with a revision that is no number", true, []string{"task", "move", uuidLike, "ready", "--expected-revision", "one"}},
	{"task move without a state", true, []string{"task", "move", uuidLike, "--expected-revision", "1"}},
	{"task move checks the ID before the revision number", true, []string{"task", "move", "not-a-uuid", "ready", "--expected-revision", "one"}},
	{"task move checks the required flag before the ID", true, []string{"task", "move", "not-a-uuid", "ready"}},
	{"task move reaches the database", true, []string{"task", "move", uuidLike, "ready", "--expected-revision", "1", "--reason", "r"}},
	{"task subject add without a key", true, []string{"task", "subject", "add", uuidLike}},
	{"task subject add with an ID that is no UUID", true, []string{"task", "subject", "add", "not-a-uuid", "k"}},
	{"task subject add reaches the database", true, []string{"task", "subject", "add", uuidLike, "k"}},

	{"decision propose without a subject", true, []string{"decision", "propose", "--title", "t", "--context", "c", "--choose", "k:s", "--rationale", "r", "--expected-latest-revision", "0"}},
	{"decision propose without a title", true, []string{"decision", "propose", "s", "--context", "c", "--choose", "k:s", "--rationale", "r", "--expected-latest-revision", "0"}},
	{"decision propose without a context", true, []string{"decision", "propose", "s", "--title", "t", "--choose", "k:s", "--rationale", "r", "--expected-latest-revision", "0"}},
	{"decision propose without a choice", true, []string{"decision", "propose", "s", "--title", "t", "--context", "c", "--rationale", "r", "--expected-latest-revision", "0"}},
	{"decision propose without a rationale", true, []string{"decision", "propose", "s", "--title", "t", "--context", "c", "--choose", "k:s", "--expected-latest-revision", "0"}},
	{"decision propose without an expected revision", true, []string{"decision", "propose", "s", "--title", "t", "--context", "c", "--choose", "k:s", "--rationale", "r"}},
	{"decision propose with a revision that is no number", true, []string{"decision", "propose", "s", "--title", "t", "--context", "c", "--choose", "k:s", "--rationale", "r", "--expected-latest-revision", "zero"}},
	{"decision propose with a choice without a colon", true, []string{"decision", "propose", "s", "--title", "t", "--context", "c", "--choose", "nokey", "--rationale", "r", "--expected-latest-revision", "0"}},
	{"decision propose with an alternative without a reason", true, []string{"decision", "propose", "s", "--title", "t", "--context", "c", "--choose", "k:s", "--rationale", "r", "--expected-latest-revision", "0", "--alt", "a:b"}},
	{"decision propose with a reference without an equals sign", true, []string{"decision", "propose", "s", "--title", "t", "--context", "c", "--choose", "k:s", "--rationale", "r", "--expected-latest-revision", "0", "--ref", "label"}},
	{"decision propose checks the revision before the choice", true, []string{"decision", "propose", "s", "--title", "t", "--context", "c", "--choose", "nokey", "--rationale", "r", "--expected-latest-revision", "zero", "--alt", "a:b", "--ref", "label"}},
	{"decision propose checks the choice before the alternatives", true, []string{"decision", "propose", "s", "--title", "t", "--context", "c", "--choose", "nokey", "--rationale", "r", "--expected-latest-revision", "0", "--alt", "a:b", "--ref", "label"}},
	{"decision propose checks the alternatives before the references", true, []string{"decision", "propose", "s", "--title", "t", "--context", "c", "--choose", "k:s", "--rationale", "r", "--expected-latest-revision", "0", "--alt", "a:b", "--ref", "label"}},
	{"decision propose checks the first bad alternative", true, []string{"decision", "propose", "s", "--title", "t", "--context", "c", "--choose", "k:s", "--rationale", "r", "--expected-latest-revision", "0", "--alt", "a:A:r", "--alt", "b:B"}},
	{"decision propose checks the required flags first", true, []string{"decision", "propose", "s", "--choose", "nokey", "--expected-latest-revision", "zero"}},
	{"decision propose reaches the database", true, []string{"decision", "propose", "s", "--title", "t", "--context", "c", "--choose", "k:s", "--rationale", "r", "--expected-latest-revision", "-3", "--alt", "a:A:r:with colons", "--ref", "l=https://e.example/?a=b", "--owner", "h", "--reconsider", "--what-changed", "w"}},
	{"decision show without a subject", true, []string{"decision", "show"}},
	{"decision show with a revision that is no number", true, []string{"decision", "show", "s", "--revision", "abc"}},
	{"decision show reaches the database", true, []string{"decision", "show", "s", "--revision", "2"}},
	{"decision accept without a subject", true, []string{"decision", "accept", "--revision", "1", "--hash", hash64}},
	{"decision accept without a revision", true, []string{"decision", "accept", "s", "--hash", hash64}},
	{"decision accept without a hash", true, []string{"decision", "accept", "s", "--revision", "1"}},
	{"decision accept with a revision that is no number", true, []string{"decision", "accept", "s", "--revision", "one", "--hash", hash64}},
	{"decision accept with a short hash", true, []string{"decision", "accept", "s", "--revision", "1", "--hash", "abcd"}},
	{"decision accept with a hash that is no hex", true, []string{"decision", "accept", "s", "--revision", "1", "--hash", strings.Repeat("zz", 32)}},
	{"decision accept checks the revision before the hash", true, []string{"decision", "accept", "s", "--revision", "one", "--hash", "abcd"}},
	{"decision accept with an upper case hash reaches the database", true, []string{"decision", "accept", "s", "--revision", "0", "--hash", strings.ToUpper(hash64), "--reason", "r"}},
	{"decision reject without a reason", true, []string{"decision", "reject", "s", "--revision", "1", "--hash", hash64}},
	{"decision reject checks the required flags in name order", true, []string{"decision", "reject", "s"}},
	{"decision reject reaches the database", true, []string{"decision", "reject", "s", "--revision", "1", "--hash", hash64, "--reason", "r"}},

	{"dependency declare with one argument", true, []string{"dependency", "declare", "s"}},
	{"dependency declare with three arguments", true, []string{"dependency", "declare", "s", "d", "e"}},
	{"dependency declare reaches the database", true, []string{"dependency", "declare", "s", "d"}},
	{"dependency record without a key", true, []string{"dependency", "record", "--label", "v1", "--hash", hash64}},
	{"dependency record without a label", true, []string{"dependency", "record", "d", "--hash", hash64}},
	{"dependency record without a hash or a file", true, []string{"dependency", "record", "d", "--label", "v1"}},
	{"dependency record with a hash and a file", true, []string{"dependency", "record", "d", "--label", "v1", "--hash", hash64, "--content-file", "x"}},
	{"dependency record with a short hash", true, []string{"dependency", "record", "d", "--label", "v1", "--hash", "abcd"}},
	{"dependency record with a file that is not there", true, []string{"dependency", "record", "d", "--label", "v1", "--content-file", "testdata/golden/not-there"}},
	{"dependency record with a directory for a file", true, []string{"dependency", "record", "d", "--label", "v1", "--content-file", "."}},
	{"dependency record with a time that is no RFC 3339", true, []string{"dependency", "record", "d", "--label", "v1", "--hash", hash64, "--observed-at", "yesterday"}},
	{"dependency record checks the hash before the time", true, []string{"dependency", "record", "d", "--label", "v1", "--hash", "abcd", "--observed-at", "yesterday"}},
	{"dependency record checks the label before the hash", true, []string{"dependency", "record", "d", "--hash", "abcd"}},
	{"dependency record reaches the database", true, []string{"dependency", "record", "d", "--label", "v1", "--hash", hash64, "--observed-at", "2026-01-02T03:04:05.123456+07:00", "--source", "fixture"}},
	{"validation record without a subject", true, []string{"validation", "record", "--revision", "1", "--hash", hash64, "--result", "supported", "--rationale", "r"}},
	{"validation record without a result", true, []string{"validation", "record", "s", "--revision", "1", "--hash", hash64, "--rationale", "r"}},
	{"validation record without a rationale", true, []string{"validation", "record", "s", "--revision", "1", "--hash", hash64, "--result", "supported"}},
	{"validation record with a revision that is no number", true, []string{"validation", "record", "s", "--revision", "one", "--hash", hash64, "--result", "supported", "--rationale", "r"}},
	{"validation record with a short hash", true, []string{"validation", "record", "s", "--revision", "1", "--hash", "abcd", "--result", "supported", "--rationale", "r"}},
	{"validation record with a check without an equals sign", true, []string{"validation", "record", "s", "--revision", "1", "--hash", hash64, "--result", "supported", "--rationale", "r", "--checked", "dep"}},
	{"validation record with a check that has no sequence", true, []string{"validation", "record", "s", "--revision", "1", "--hash", hash64, "--result", "supported", "--rationale", "r", "--checked", "dep=two"}},
	{"validation record checks the revision before the hash", true, []string{"validation", "record", "s", "--revision", "one", "--hash", "abcd", "--result", "supported", "--rationale", "r", "--checked", "dep"}},
	{"validation record checks the hash before the checks", true, []string{"validation", "record", "s", "--revision", "1", "--hash", "abcd", "--result", "supported", "--rationale", "r", "--checked", "dep"}},
	{"validation record checks the first bad check", true, []string{"validation", "record", "s", "--revision", "1", "--hash", hash64, "--result", "supported", "--rationale", "r", "--checked", "a=1", "--checked", "b", "--checked", "c=x"}},
	{"validation record reaches the database", true, []string{"validation", "record", "s", "--revision", "1", "--hash", hash64, "--result", "supported", "--rationale", "r", "--checked", "a=b=1", "--checked", "c=2"}},
	{"revalidation scan with an argument", true, []string{"revalidation", "scan", "x"}},
	{"revalidation scan reaches the database", true, []string{"revalidation", "scan"}},
	{"revalidation list with an argument", true, []string{"revalidation", "list", "x"}},
	{"revalidation list reaches the database", true, []string{"revalidation", "list", "--state", "open"}},
	{"brief without a task", true, []string{"brief"}},
	{"brief with an ID that is no UUID", true, []string{"brief", "not-a-uuid"}},
	{"brief with two IDs", true, []string{"brief", uuidLike, uuidLike}},
	{"brief reaches the database", true, []string{"brief", uuidLike}},
}

// TestGoldenNormalizerIgnoresWhatTheMachineDecides: the version of the server, with
// the build a distribution adds to it, and the number and the times of the
// migrations, are what differs between the machine that records a golden and the one
// that compares it (a CI run applies every migration in one second, a database that
// has had them for a while has one second each), and none of it may show.
func TestGoldenNormalizerIgnoresWhatTheMachineDecides(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"18.6 (Debian 18.6-1.pgdg13+2)", "18.7 (Debian 18.7-1.pgdg13+5)", "19.0", "18.7 (Ubuntu 18.7-1)"} {
		got := newNormalizer("").apply("postgres: ok (server_version=" + version + ")\n")
		if want := "postgres: ok (server_version=<version>)\n"; got != want {
			t.Errorf("doctor with server %q = %q, want %q", version, got, want)
		}
	}

	line := func(name, at string) string { return "applied  " + name + "  " + at + "\n" }
	oneSecond := line("0001_a.sql", "2026-11-26T10:00:00Z") + line("0002_b.sql", "2026-11-26T10:00:00Z") + line("0003_c.sql", "2026-11-26T10:00:00Z")
	manySeconds := line("0001_a.sql", "2026-01-02T10:00:00Z") + line("0002_b.sql", "2026-02-03T11:00:01+07:00") + line("0003_c.sql", "2026-03-04T12:00:02.5Z") +
		line("0004_d.sql", "2026-03-05T12:00:02Z") + line("0005_e.sql", "2026-03-06T12:00:03Z") + line("0006_f.sql", "2026-03-07T12:00:04Z")
	const want = "applied  <migration>  <time>\n"
	for name, in := range map[string]string{"one second": oneSecond, "many seconds": manySeconds, "one migration": line("0001_a.sql", "2026-11-26T10:00:00Z")} {
		if got := collapseMigrationStatus(in); got != want {
			t.Errorf("migrate status, %s: %q, want %q", name, got, want)
		}
	}
	// A migration that is not applied yet is a line of its own.
	if got, want := collapseMigrationStatus(oneSecond+"pending  0004_d.sql\n"), want+"pending  <migration>\n"; got != want {
		t.Errorf("migrate status with a pending migration: %q, want %q", got, want)
	}
}

// TestGoldenErrorsAndUsage runs every line of noDatabaseCases in text and with
// --json and compares what it printed with the transcripts. It needs no database.
func TestGoldenErrorsAndUsage(t *testing.T) {
	t.Parallel()
	for _, mode := range []struct {
		file string
		args []string
	}{{"errors.text.golden", nil}, {"errors.json.golden", []string{"--json"}}} {
		t.Run(mode.file, func(t *testing.T) {
			t.Parallel()
			names := map[string]bool{}
			n := newNormalizer("")
			var blocks []string
			for _, c := range noDatabaseCases {
				if names[c.name] {
					t.Fatalf("two golden cases are called %q", c.name)
				}
				names[c.name] = true
				var args []string
				if c.scoped {
					args = append(args, "--workspace", "w", "--as", "a")
				}
				args = append(append(args, c.args...), mode.args...)
				r := runCLI(t, config.Config{OIDCIssuer: goldenIssuer}, args...)
				blocks = append(blocks, n.block(c.name, args, r))
			}
			checkGolden(t, mode.file, blocks)
		})
	}
}
