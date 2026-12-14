package dgrep

import (
	"context"
	"strings"
	"testing"
)

// The log of a service that logs one harmless line containing "fail" and a
// warning naming an exception class, as Docker returns it with timestamps.
var sampleLog = []string{
	"2026-12-14T10:00:00.000000001Z INFO Server starting",
	"2026-12-14T10:00:00.000000002Z INFO If connection to the dashboard fails, retrying",
	`2026-12-14T10:00:00.000000003Z {"level":"WARN","loggerName":"com.example.UnauthorizedExceptionMapper","message":"Unauthenticated request"}`,
	"2026-12-14T10:00:00.000000004Z INFO Server ready",
}

func run(t *testing.T, c *cfg, lines []string) error {
	t.Helper()
	if err := c.prerun(context.Background(), []string{"app"}); err != nil {
		t.Fatalf("prerun: %v", err)
	}
	s := newScan()
	for _, line := range lines {
		c.scanLine(s, line)
	}
	return c.report(context.Background(), s)
}

func TestIgnoreMatching(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cfg     cfg
		lines   []string
		wantErr string
	}{{
		name:    "std-errors catches both lines without ignores",
		cfg:     cfg{IgnoreCase: true, DefaultErrors: true},
		lines:   sampleLog,
		wantErr: "found 2 not-expected matches",
	}, {
		name: "ignored lines skip std-errors",
		cfg: cfg{IgnoreCase: true, DefaultErrors: true, IgnoreMatching: []string{
			"dashboard fails",
			`"loggerName":"com\.example\.UnauthorizedExceptionMapper".*"message":"Unauthenticated request"`,
		}},
		lines: sampleLog,
	}, {
		name:    "other lines are still checked by every pattern",
		cfg:     cfg{IgnoreCase: true, DefaultErrors: true, IgnoreMatching: []string{"dashboard fails", "UnauthorizedExceptionMapper"}},
		lines:   append(sampleLog, "2026-12-14T10:00:01Z ERROR connection to database failed"),
		wantErr: "found 2 not-expected matches", // ERROR and FAIL
	}, {
		name:  "ignored lines skip --ne",
		cfg:   cfg{IgnoreCase: true, NotExpected: []string{"retrying"}, IgnoreMatching: []string{"dashboard"}},
		lines: sampleLog,
	}, {
		name:  "ignored lines still count for -e",
		cfg:   cfg{IgnoreCase: true, Patterns: []string{"dashboard fails"}, NotExpected: []string{"fail"}, IgnoreMatching: []string{"dashboard"}},
		lines: sampleLog,
	}, {
		name:  "patterns anchor after the timestamp",
		cfg:   cfg{IgnoreCase: true, NotExpected: []string{"fail"}, IgnoreMatching: []string{"^INFO If connection to the dashboard fails, retrying$"}},
		lines: sampleLog,
	}, {
		name:    "an ignore pattern that matches nothing fails",
		cfg:     cfg{IgnoreCase: true, DefaultErrors: true, IgnoreMatching: []string{"dashboard fails", "UnauthorizedExceptionMapper", "no such line"}},
		lines:   sampleLog,
		wantErr: "--ignore-matching pattern(s) matched no line: [no such line]",
	}, {
		name:    "ignore patterns follow --ignore-case",
		cfg:     cfg{IgnoreCase: false, NotExpected: []string{"fails"}, IgnoreMatching: []string{"DASHBOARD"}},
		lines:   sampleLog,
		wantErr: "found 1 not-expected matches",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			err := run(t, &tc.cfg, tc.lines)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("want success, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestIgnoreMatchingValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cfg     cfg
		wantErr string
	}{{
		name:    "needs a not-expected check",
		cfg:     cfg{Patterns: []string{"ready"}, IgnoreMatching: []string{"x"}},
		wantErr: "--ignore-matching needs --ne or --std-errors",
	}, {
		name:    "invalid regular expression",
		cfg:     cfg{DefaultErrors: true, IgnoreMatching: []string{"("}},
		wantErr: "invalid --ignore-matching pattern",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.prerun(context.Background(), []string{"app"})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestStripTimestamp(t *testing.T) {
	for in, want := range map[string]string{
		"2026-12-14T10:00:00.123456789Z INFO ready": "INFO ready",
		"2026-12-14T10:00:00Z INFO ready":           "INFO ready",
		"INFO ready":                                "INFO ready",
		"no-timestamp":                              "no-timestamp",
	} {
		if got := stripTimestamp(in); got != want {
			t.Errorf("stripTimestamp(%q) = %q, want %q", in, got, want)
		}
	}
}
