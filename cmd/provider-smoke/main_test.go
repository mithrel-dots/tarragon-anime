package main

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"tarragon-anime/internal/provider/providertest"
)

func TestSummaryCountsLeafChecksAndNeverPassesSkippedOrMissingTests(t *testing.T) {
	for _, test := range []struct {
		name, action, want      string
		checks                  map[string]*check
		passed, failed, skipped int
	}{
		{"pass", "pass", "PASS", map[string]*check{"TestLive": {action: "pass"}}, 1, 0, 0},
		{"nested failure", "fail", "FAIL", map[string]*check{
			"TestLive": {action: "fail"}, "TestLive/sub": {action: "pass"}, "TestLive/dub": {action: "fail"},
		}, 1, 1, 0},
		{"missing browser", "pass", "INCOMPLETE", map[string]*check{"TestLive": {action: "skip"}}, 0, 0, 1},
		{"no matching tests", "pass", "ERROR", nil, 0, 0, 0},
		{"build failure", "fail", "FAIL", nil, 0, 0, 0},
		{"interrupted", "", "FAIL", map[string]*check{"TestLive": {}}, 0, 1, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := result{action: test.action, checks: test.checks}
			status, passed, failed, skipped := r.summary()
			if status != test.want || passed != test.passed || failed != test.failed || skipped != test.skipped {
				t.Fatalf("summary = %s %d/%d/%d", status, passed, failed, skipped)
			}
		})
	}
}

func TestReportRequiresEverySelectedPlaybackCheck(t *testing.T) {
	for _, tt := range []struct {
		name, missing, unverified string
		want                      []string
	}{
		{
			name:    "missing slime test",
			missing: "TestLiveMyStreamSlimeSeason4",
			want:    []string{"| animeflix | INCOMPLETE | 2 |", "TestLiveMyStreamSlimeSeason4/sub: check missing"},
		},
		{
			name:    "missing slime dub leaf",
			missing: "TestLiveMyStreamSlimeSeason4/dub",
			want:    []string{"| animeflix | INCOMPLETE | 3 |", "TestLiveMyStreamSlimeSeason4/dub: check missing"},
		},
		{
			name:       "missing media verification",
			unverified: "TestLiveAnimePahe",
			want:       []string{"| animepahe | INCOMPLETE | 1 |", "TestLiveAnimePahe: media verification missing"},
		},
		{
			name: "complete",
			want: []string{"| anipub | PASS | 6 |", "| animeflix | PASS | 4 |", "| allanime | PASS | 3 |", "| animepahe | PASS | 1 |", "| anineko | PASS | 5 |"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			results := newResults()
			for _, provider := range providers {
				pkg := packagePrefix + provider.name
				for _, name := range provider.checks {
					if name == tt.missing || strings.HasPrefix(name, tt.missing+"/") {
						continue
					}
					if name != tt.unverified {
						consume(results, event{Action: "output", Package: pkg, Test: name, Output: "=== ATTR  " + name + " " + providertest.MediaVerified + " true\n"})
					}
					consume(results, event{Action: "pass", Package: pkg, Test: name})
				}
				consume(results, event{Action: "pass", Package: pkg})
			}
			var output strings.Builder
			wantOK := tt.missing == "" && tt.unverified == ""
			if ok := report(&output, results, time.Unix(0, 0), nil); ok != wantOK {
				t.Fatalf("report success = %t, want %t:\n%s", ok, wantOK, output.String())
			}
			for _, want := range tt.want {
				if !strings.Contains(output.String(), want) {
					t.Fatalf("missing %q in report:\n%s", want, output.String())
				}
			}
		})
	}
}

func TestLiveSelectorMatchesRequiredTests(t *testing.T) {
	selector := regexp.MustCompile(liveSelector())
	for _, provider := range providers {
		for _, name := range provider.checks {
			root, _, _ := strings.Cut(name, "/")
			if !selector.MatchString(root) {
				t.Errorf("selector misses %s / %s", provider.name, root)
			}
		}
	}
	if selector.MatchString("TestLiveMyStreamApothecaryDiaries") {
		t.Error("selector includes a live test outside the smoke suite")
	}
}

func TestDiagnosticTailChunkedStderr(t *testing.T) {
	var stderr diagnosticTail
	// The writer can split a URL or its terminating newline anywhere.
	chunks := []string{
		"oversized https://example.test/" + strings.Repeat("a", diagnosticLimit/2),
		strings.Repeat("a", diagnosticLimit/2) + "oversized-sentinel",
		"\nuseful stderr https:",
		"//example.test/short-sentinel",
		"\nunterminated oversized https://example.test/" + strings.Repeat("a", diagnosticLimit),
		"unterminated-sentinel",
	}
	for _, chunk := range chunks {
		if n, err := stderr.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("write = %d, %v; want %d, nil", n, err, len(chunk))
		}
		if len(stderr.text) > diagnosticLimit {
			t.Fatal("diagnostic buffer exceeded its limit")
		}
	}
	if got := stderr.detail(); got != "useful stderr [URL]" {
		t.Fatalf("detail = %q", got)
	}
}

func TestDiagnosticTailEvictsWholeLines(t *testing.T) {
	var output diagnosticTail
	output.add("https://example.test/" + strings.Repeat("a", diagnosticLimit/2) + "/evicted-sentinel\n")
	useful := "useful " + strings.Repeat("b", diagnosticLimit/2) + "\n"
	last := "last line without a newline"
	output.add(useful)
	output.add(last)
	if string(output.text) != useful+last {
		t.Fatal("tail did not retain exactly the latest whole lines")
	}
}

func TestEventReportPreservesDiagnosticsAndRedactsSignedURLs(t *testing.T) {
	results := newResults()
	for _, e := range []event{
		{Action: "run", Package: packagePrefix + "anipub", Test: "TestLive/sub"},
		{Action: "output", Package: packagePrefix + "anipub", Test: "TestLive/sub", Output: "https://media.test/" + strings.Repeat("a", diagnosticLimit)},
		{Action: "output", Package: packagePrefix + "anipub", Test: "TestLive/sub", Output: "test-secret\n    live_test.go:10: HTTP 403 https://media.test/x?token=secret"},
		{Action: "fail", Package: packagePrefix + "anipub", Test: "TestLive/sub"},
		{Action: "fail", Package: packagePrefix + "anipub", Elapsed: 1.25},
		{Action: "output", Package: packagePrefix + "animeflix", Output: "https://media.test/" + strings.Repeat("a", diagnosticLimit) + "package-secret\nuseful package error"},
	} {
		consume(results, e)
	}
	var output strings.Builder
	if report(&output, results, time.Unix(0, 0), errors.New("exit status 1")) {
		t.Fatal("failed run reported success")
	}
	text := output.String()
	for _, want := range []string{"| anipub | FAIL | 0 | 1 | 0 | 1.2 |", "HTTP 403 [URL]", "| animeflix | ERROR", "**animeflix:** useful package error", "Runner: exit status 1"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in report:\n%s", want, text)
		}
	}
	if strings.Contains(text, "secret") {
		t.Fatal("signed URL leaked into report")
	}
}
