// provider-smoke runs the opt-in provider integration tests and summarizes their
// JSON event stream without confusing successful builds with working providers.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"tarragon-anime/internal/provider/providertest"
)

const packagePrefix = "tarragon-anime/internal/provider/"
const slime = "That_Time_I_Got_Reincarnated_as_a_Slime_Season_4"

// Required playback leaves, using the names emitted by go test -json.
var providers = []struct {
	name   string
	checks []string
}{
	{"anipub", []string{
		"TestLiveNativeStreams/" + slime + "/sub",
		"TestLiveNativeStreams/" + slime + "/dub",
		"TestLiveNativeStreams/Frieren:_Beyond_Journey's_End/sub",
		"TestLiveNativeStreams/Frieren:_Beyond_Journey's_End/dub",
		"TestLiveNativeStreams/Cowboy_Bebop/sub",
		"TestLiveNativeStreams/Cowboy_Bebop/dub",
	}},
	{"animeflix", []string{
		"TestLiveMyStream/sub",
		"TestLiveMyStream/dub",
		"TestLiveMyStreamSlimeSeason4/sub",
		"TestLiveMyStreamSlimeSeason4/dub",
	}},
	{"allanime", []string{
		"TestLiveBrowserStreamsAcrossTitles/Frieren",
		"TestLiveBrowserStreamsAcrossTitles/Steins;Gate",
		"TestLiveBrowserStreamsAcrossTitles/Cowboy_Bebop",
	}},
	{"animepahe", []string{"TestLiveAnimePahe"}},
	{"anineko", []string{
		"TestLiveStreams/One_Piece/sub",
		"TestLiveStreams/One_Piece/dub",
		"TestLiveStreams/" + slime + "/sub",
		"TestLiveStreams/" + slime + "/dub",
		"TestLiveStreams/" + slime + "/sub/latest",
	}},
}

func liveSelector() string {
	roots := make(map[string]bool)
	for _, provider := range providers {
		for _, name := range provider.checks {
			root, _, _ := strings.Cut(name, "/")
			roots[root] = true
		}
	}
	var tests []string
	for root := range roots {
		tests = append(tests, regexp.QuoteMeta(root))
	}
	sort.Strings(tests)
	return "^(" + strings.Join(tests, "|") + ")$"
}

type event struct {
	Action, Package, Test, Output string
	Elapsed                       float64
}

type check struct {
	action        string
	output        diagnosticTail
	mediaVerified bool
}

type result struct {
	action   string
	elapsed  float64
	checks   map[string]*check
	expected []string
	output   diagnosticTail
}

func newResults() map[string]*result {
	results := make(map[string]*result)
	for _, provider := range providers {
		results[provider.name] = &result{checks: make(map[string]*check), expected: provider.checks}
	}
	return results
}

const diagnosticLimit = 16 * 1024

type diagnosticTail struct {
	text      []byte
	lineStart int
	discard   bool
}

func (d *diagnosticTail) Write(p []byte) (int, error) {
	d.add(string(p))
	return len(p), nil
}

func (d *diagnosticTail) add(chunk string) {
	for chunk != "" {
		newline := strings.IndexByte(chunk, '\n')
		size := len(chunk)
		if newline >= 0 {
			size = newline + 1
		}
		if !d.discard {
			excess := len(d.text) + size - diagnosticLimit
			if excess > d.lineStart {
				// The current line cannot fit even with all older lines evicted.
				d.text = d.text[:d.lineStart]
				d.discard = true
			} else {
				if excess > 0 {
					// Evict full lines, including the newline at or after the cutoff.
					cut := excess + bytes.IndexByte(d.text[excess-1:d.lineStart], '\n')
					d.text = d.text[:copy(d.text, d.text[cut:])]
					d.lineStart -= cut
				}
				d.text = append(d.text, chunk[:size]...)
			}
		}
		if newline >= 0 {
			d.lineStart = len(d.text)
			d.discard = false
		}
		chunk = chunk[size:]
	}
}

func (d *diagnosticTail) detail() string {
	if text := diagnostic(string(d.text)); text != "" {
		return text
	}
	return "No completed check or diagnostic; inspect the runner error."
}

func consume(results map[string]*result, e event) {
	r := results[strings.TrimPrefix(e.Package, packagePrefix)]
	if r == nil {
		return
	}
	if e.Test == "" {
		if e.Action == "pass" || e.Action == "fail" || e.Action == "skip" {
			r.action, r.elapsed = e.Action, e.Elapsed
		}
		r.output.add(e.Output)
		return
	}
	c := r.checks[e.Test]
	if c == nil {
		c = &check{}
		r.checks[e.Test] = c
	}
	c.output.add(e.Output)
	if e.Action == "output" && e.Output == "=== ATTR  "+e.Test+" "+providertest.MediaVerified+" true\n" {
		c.mediaVerified = true
	}
	if e.Action == "pass" || e.Action == "fail" || e.Action == "skip" {
		c.action = e.Action
	}
}

// Count only leaf tests: a failed subtest also fails its parent, but represents
// just one failed playback check. A skipped parent with no children still counts.
func (r *result) leaves() []string {
	var names []string
	for name := range r.checks {
		// Go also uses slashes within subtest names, e.g. /sub and /sub/latest.
		if slices.Contains(r.expected, name) {
			names = append(names, name)
			continue
		}
		parent := false
		for other := range r.checks {
			if strings.HasPrefix(other, name+"/") {
				parent = true
				break
			}
		}
		if !parent {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func (r *result) missingChecks() []string {
	var missing []string
	for _, name := range r.expected {
		c := r.checks[name]
		switch {
		case c == nil:
			missing = append(missing, name+": check missing")
		case c.action == "pass" && !c.mediaVerified:
			missing = append(missing, name+": media verification missing")
		}
	}
	return missing
}

func (r *result) summary() (status string, passed, failed, skipped int) {
	for _, name := range r.leaves() {
		switch r.checks[name].action {
		case "pass":
			passed++
		case "skip":
			skipped++
		default:
			failed++ // Interrupted tests are not successful checks.
		}
	}
	switch {
	case r.action == "fail" || failed > 0:
		status = "FAIL"
	case skipped > 0 || r.action == "skip":
		status = "INCOMPLETE"
	case r.action != "pass" || passed == 0:
		status = "ERROR"
	case len(r.missingChecks()) > 0:
		status = "INCOMPLETE"
	default:
		status = "PASS"
	}
	return
}

var urls = regexp.MustCompile(`https?://[^\s"<>]+`)

func diagnostic(output string) string {
	var lines []string
	for line := range strings.SplitSeq(output, "\n") {
		if len(line) > diagnosticLimit {
			continue
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "===") || strings.HasPrefix(line, "---") || strings.HasPrefix(line, "PASS") || strings.HasPrefix(line, "FAIL") || strings.HasPrefix(line, "browser:") {
			continue
		}
		lines = append(lines, line)
	}
	text := strings.Join(lines, " ")
	// Live diagnostics can contain signed media URLs. Keep those out of reports.
	text = urls.ReplaceAllString(text, "[URL]")
	text = strings.Join(strings.Fields(text), " ")
	if len(text) > 400 {
		text = text[:400] + "…"
	}
	return strings.NewReplacer("|", "\\|", "`", "'", "<", "&lt;", ">", "&gt;").Replace(text)
}

func report(w io.Writer, results map[string]*result, started time.Time, runErr error) bool {
	fmt.Fprintf(w, "# Provider smoke tests\n\nStarted: %s\n\n", started.UTC().Format(time.RFC3339))
	fmt.Fprintln(w, "Live catalogue, stream resolution, and media checks. No watch progress is written.")
	fmt.Fprintln(w, "\n| Provider | Result | Passed | Failed | Skipped | Seconds |")
	fmt.Fprintln(w, "| --- | --- | ---: | ---: | ---: | ---: |")
	ok := runErr == nil
	for _, provider := range providers {
		name := provider.name
		r := results[name]
		status, passed, failed, skipped := r.summary()
		ok = ok && status == "PASS"
		fmt.Fprintf(w, "| %s | %s | %d | %d | %d | %.1f |\n", name, status, passed, failed, skipped, r.elapsed)
	}
	if !ok {
		fmt.Fprintln(w, "\n## Failures, skipped and missing checks")
		for _, provider := range providers {
			name := provider.name
			r := results[name]
			status, _, _, _ := r.summary()
			if status == "PASS" {
				continue
			}
			shown := false
			for _, test := range r.leaves() {
				c := r.checks[test]
				if c.action != "pass" {
					fmt.Fprintf(w, "\n- **%s / %s:** %s\n", name, test, c.output.detail())
					shown = true
				}
			}
			if status == "INCOMPLETE" && r.action == "pass" {
				for _, missing := range r.missingChecks() {
					fmt.Fprintf(w, "\n- **%s / %s**\n", name, missing)
					shown = true
				}
			}
			if !shown {
				fmt.Fprintf(w, "\n- **%s:** %s\n", name, r.output.detail())
			}
		}
		if runErr != nil {
			fmt.Fprintf(w, "\nRunner: %s\n", diagnostic(runErr.Error()))
		}
	}
	return ok
}

func run() int {
	output := flag.String("output", "", "also save the Markdown report to this file")
	timeout := flag.Duration("timeout", 15*time.Minute, "Go test timeout per provider package")
	flag.Parse()
	if *timeout <= 0 || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: provider-smoke [-output report.md] [-timeout 15m]")
		return 2
	}
	started := time.Now()
	results := newResults()
	args := []string{"test", "-json", "-tags=live", "-count=1", "-p=1", "-timeout=" + timeout.String(), "-run", liveSelector()}
	for _, provider := range providers {
		args = append(args, "./internal/provider/"+provider.name)
	}
	cmd := exec.Command("go", args...)
	cmd.Env = append(os.Environ(), "ANIME_LIVE_MEDIA=1")
	var stderr diagnosticTail
	cmd.Stderr = &stderr
	pipe, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err == nil {
		scanner := bufio.NewScanner(pipe)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			var e event
			if decodeErr := json.Unmarshal(scanner.Bytes(), &e); decodeErr != nil {
				err = fmt.Errorf("decode Go test output: %w", decodeErr)
				break
			}
			consume(results, e)
			if e.Test == "" && e.Action == "start" {
				fmt.Fprintf(os.Stderr, "Testing %s…\n", strings.TrimPrefix(e.Package, packagePrefix))
			}
		}
		if scanner.Err() != nil {
			err = scanner.Err()
		}
		if err != nil {
			_ = cmd.Process.Kill()
		}
		if waitErr := cmd.Wait(); err == nil {
			err = waitErr
		}
	}
	if detail := diagnostic(string(stderr.text)); detail != "" {
		fmt.Fprintln(os.Stderr, detail)
	}
	var text strings.Builder
	ok := report(&text, results, started, err)
	fmt.Print(text.String())
	if *output != "" {
		if err := os.WriteFile(*output, []byte(text.String()), 0644); err != nil {
			fmt.Fprintln(os.Stderr, "save report:", err)
			return 2
		}
	}
	if !ok {
		return 1
	}
	return 0
}

func main() { os.Exit(run()) }
