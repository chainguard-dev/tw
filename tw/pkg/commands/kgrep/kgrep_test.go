package kgrep

import (
	"context"
	"strings"
	"testing"
)

// The log of a pod that logs one harmless line containing "Exception" and one
// containing "FAIL". kubectl logs carry no timestamp prefix.
var sampleLog = []string{
	"INFO Server starting",
	`{"level":"WARN","loggerName":"com.example.UnauthorizedExceptionMapper","message":"Unauthenticated request"}`,
	"INFO exit_on_FAILure=true",
	"INFO Server ready",
}

func run(t *testing.T, c *cfg, lines []string) error {
	t.Helper()
	if err := c.prerun(context.Background(), []string{"deployment/app"}); err != nil {
		t.Fatalf("prerun: %v", err)
	}
	s := newScan()
	for _, line := range lines {
		c.scanLine(s, "app-0", "default", line)
	}
	return c.report(context.Background(), s, "deployment/app")
}

func TestIgnoreMatching(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cfg     cfg
		lines   []string
		wantErr string
	}{{
		name:    "std-errors catches both lines without ignores",
		cfg:     cfg{DefaultErrors: true},
		lines:   sampleLog,
		wantErr: "found 2 not-expected matches",
	}, {
		name:  "ignored lines skip std-errors",
		cfg:   cfg{DefaultErrors: true, IgnoreMatching: []string{"UnauthorizedExceptionMapper.*Unauthenticated request", "^INFO exit_on_FAILure=true$"}},
		lines: sampleLog,
	}, {
		name:    "other lines are still checked by every pattern",
		cfg:     cfg{DefaultErrors: true, IgnoreMatching: []string{"UnauthorizedExceptionMapper", "exit_on_FAILure"}},
		lines:   append(sampleLog, "java.lang.IllegalStateException: broken"),
		wantErr: "found 1 not-expected matches",
	}, {
		name:  "ignored lines still count for -e",
		cfg:   cfg{Patterns: []string{"exit_on"}, NotExpected: []string{"FAIL"}, IgnoreMatching: []string{"exit_on"}},
		lines: sampleLog,
	}, {
		name:    "an ignore pattern that matches nothing fails",
		cfg:     cfg{DefaultErrors: true, IgnoreMatching: []string{"UnauthorizedExceptionMapper", "exit_on_FAILure", "no such line"}},
		lines:   sampleLog,
		wantErr: "--ignore-matching pattern(s) matched no line: [no such line]",
	}, {
		name:  "ignore patterns follow --ignore-case",
		cfg:   cfg{IgnoreCase: true, NotExpected: []string{"failure"}, IgnoreMatching: []string{"EXIT_ON"}},
		lines: sampleLog,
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
			err := tc.cfg.prerun(context.Background(), []string{"deployment/app"})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}
