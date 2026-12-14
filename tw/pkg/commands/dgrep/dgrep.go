package dgrep

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/chainguard-dev/clog"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	DefaultTimeout = 15 * time.Second
)

// Common error patterns for --std-errors flag
var commonErrorPatterns = []string{
	"ERROR",
	"FATAL",
	"FAIL",
	"Exception",
	"panic",
	"Traceback.*most.recent.call",
	"command not found",
	"java.lang.*Exception",
	"segmentation fault",
	"org.jruby.exceptions",
	"Gem::MissingSpecError",
	"Permission denied",
}

type cfg struct {
	Container          string
	Timeout            time.Duration
	IgnoreCase         bool
	Retry              int
	Patterns           []string
	NotExpected        []string
	NotExpectedExclude []string
	IgnoreMatching     []string
	InvertMatch        bool
	DefaultErrors      bool

	compiled            []*regexp.Regexp
	notExpectedCompiled []*regexp.Regexp
	ignoreCompiled      []*regexp.Regexp
	highlighter         func(string) string
}

func Command() *cobra.Command {
	cfg := &cfg{}

	cmd := &cobra.Command{
		Use:          "dgrep CONTAINER [PATTERN]",
		Short:        "Simple docker container log grepping",
		Args:         cobra.MinimumNArgs(1),
		SilenceUsage: true,
		PreRunE: func(cmd *cobra.Command, args []string) error {
			return cfg.prerun(cmd.Context(), args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return cfg.Run(cmd)
		},
	}

	cmd.Flags().DurationVarP(&cfg.Timeout, "timeout", "t", DefaultTimeout, "time to wait for logs to appear")
	cmd.Flags().IntVarP(&cfg.Retry, "retry", "r", 3, "number of times to retry a failed request")
	cmd.Flags().BoolVarP(&cfg.IgnoreCase, "ignore-case", "i", true, "toggle to ignore case for the match")
	cmd.Flags().StringArrayVarP(&cfg.Patterns, "regexp", "e", nil, "regular expression to match (must be present)")
	cmd.Flags().StringArrayVar(&cfg.NotExpected, "ne", nil, "regular expression that must NOT be present")
	cmd.Flags().StringArrayVar(&cfg.NotExpectedExclude, "ne-exclude", nil, "exclude specific patterns from --std-errors (only works with --std-errors)")
	cmd.Flags().StringArrayVar(&cfg.IgnoreMatching, "ignore-matching", nil, "skip lines this regular expression matches (anywhere in the line, after the Docker timestamp) when checking --ne and --std-errors; fails if it matches no line")
	cmd.Flags().BoolVar(&cfg.DefaultErrors, "std-errors", false, fmt.Sprintf("check for %d standard error patterns", len(commonErrorPatterns)))
	cmd.Flags().BoolVarP(&cfg.InvertMatch, "invert-match", "v", false, "toggle to invert the match")

	return cmd
}

func (c *cfg) Run(cmd *cobra.Command) error {
	ctx := cmd.Context()

	l := clog.FromContext(ctx).With("container", c.Container)

	attempt := 0
	err := wait.ExponentialBackoffWithContext(ctx, wait.Backoff{
		Steps:    c.Retry + 1,
		Duration: c.Timeout,
		Factor:   1.0, // Keep backoff linear
	}, func(ctx context.Context) (bool, error) {
		attempt++

		if err := c.retryableRun(ctx); err != nil {
			l.ErrorContextf(ctx, "[%d/%d] failed to run dgrep: %v", attempt, c.Retry+1, err)
			return false, nil
		}

		l.InfoContext(ctx, "dgrep succeeded", "attempt", attempt, "timeout", c.Timeout)
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("dgrep failed after %d attempt(s)", attempt)
	}

	return nil
}

func (c *cfg) retryableRun(ctx context.Context) error {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation(), client.WithTimeout(DefaultTimeout))
	if err != nil {
		return fmt.Errorf("failed to create docker client: %v", err)
	}
	defer cli.Close()

	options := container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     false,
		Timestamps: true,
	}

	// Set a timeout for the context
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, c.Timeout)
	defer cancel()

	reader, err := cli.ContainerLogs(ctx, c.Container, options)
	if err != nil {
		return fmt.Errorf("failed to get container logs: %v", err)
	}
	defer reader.Close()

	// Use stdcopy to properly handle Docker's multiplexed stream format
	var stdoutBuf, stderrBuf bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdoutBuf, &stderrBuf, reader); err != nil && err != io.EOF {
		return fmt.Errorf("error reading container logs: %v", err)
	}

	s := newScan()
	for _, buf := range []*bytes.Buffer{&stdoutBuf, &stderrBuf} {
		scanner := bufio.NewScanner(buf)
		for scanner.Scan() {
			c.scanLine(s, scanner.Text())
		}
	}

	return c.report(ctx, s)
}

// scan holds what one pass over the logs found.
type scan struct {
	matches         []match
	matchedPatterns map[int]bool
	notExpected     []match
	ignored         []match
	ignoreMatched   map[int]bool
}

func newScan() *scan {
	return &scan{
		matchedPatterns: make(map[int]bool),
		ignoreMatched:   make(map[int]bool),
	}
}

// scanLine checks one log line. A line that an --ignore-matching pattern
// matches still counts for -e, but is not checked against --ne.
func (c *cfg) scanLine(s *scan, line string) {
	for i, re := range c.compiled {
		if re.MatchString(line) {
			s.matches = append(s.matches, match{
				Container: c.Container,
				Text:      re.ReplaceAllStringFunc(line, c.highlighter),
			})
			s.matchedPatterns[i] = true
		}
	}

	// Docker prefixes each line with its timestamp; leave it out so that an
	// --ignore-matching pattern can anchor at the start of the message.
	message := stripTimestamp(line)
	ignored := false
	for i, re := range c.ignoreCompiled {
		if re.MatchString(message) {
			s.ignoreMatched[i] = true
			ignored = true
		}
	}
	if ignored {
		s.ignored = append(s.ignored, match{Container: c.Container, Text: line})
		return
	}

	for _, re := range c.notExpectedCompiled {
		if re.MatchString(line) {
			s.notExpected = append(s.notExpected, match{
				Container: c.Container,
				Text:      re.ReplaceAllStringFunc(line, c.highlighter),
			})
		}
	}
}

// report logs what the scan found and returns an error if the check failed.
func (c *cfg) report(ctx context.Context, s *scan) error {
	nmatches := len(s.matches)
	nNotExpected := len(s.notExpected)

	clog.InfoContextf(ctx, "found %d expected matches in container %s", nmatches, c.Container)
	for i, m := range s.matches {
		clog.InfoContextf(ctx, "-- [%d/%d] expected in %s: %s", i+1, nmatches, m.Container, m.Text)
	}

	if nIgnored := len(s.ignored); nIgnored > 0 {
		clog.InfoContextf(ctx, "ignored %d lines in container %s", nIgnored, c.Container)
		for i, m := range s.ignored {
			clog.InfoContextf(ctx, "-- [%d/%d] ignored in %s: %s", i+1, nIgnored, m.Container, m.Text)
		}
	}

	if nNotExpected > 0 {
		clog.InfoContextf(ctx, "found %d not-expected matches in container %s", nNotExpected, c.Container)
		for i, m := range s.notExpected {
			clog.InfoContextf(ctx, "-- [%d/%d] not-expected in %s: %s", i+1, nNotExpected, m.Container, m.Text)
		}
	}

	if c.InvertMatch && nmatches > 0 {
		return fmt.Errorf("found %d unwanted matches in container %s", nmatches, c.Container)
	}

	// Fail if any not-expected patterns were found
	if nNotExpected > 0 {
		return fmt.Errorf("found %d not-expected matches in container %s", nNotExpected, c.Container)
	}

	// Check if all expected patterns were matched (only if not using invert match)
	if !c.InvertMatch && len(c.Patterns) > 0 {
		if len(s.matchedPatterns) < len(c.compiled) {
			// Find which patterns were not matched
			var missingPatterns []string
			for i, pattern := range c.Patterns {
				if !s.matchedPatterns[i] {
					missingPatterns = append(missingPatterns, pattern)
				}
			}
			return fmt.Errorf("no match found for expected pattern(s): %v", missingPatterns)
		}
	}

	// An ignore pattern that matched nothing is stale or mistyped.
	var unused []string
	for i, pattern := range c.IgnoreMatching {
		if !s.ignoreMatched[i] {
			unused = append(unused, pattern)
		}
	}
	if len(unused) > 0 {
		return fmt.Errorf("--ignore-matching pattern(s) matched no line: %v", unused)
	}

	return nil
}

// stripTimestamp removes the RFC 3339 timestamp Docker puts at the start of
// each log line, if there is one.
func stripTimestamp(line string) string {
	ts, rest, ok := strings.Cut(line, " ")
	if !ok {
		return line
	}
	if _, err := time.Parse(time.RFC3339Nano, ts); err != nil {
		return line
	}
	return rest
}

func (c *cfg) prerun(_ context.Context, args []string) error {
	c.Container = args[0]

	// Validate --ne-exclude requires --std-errors
	if len(c.NotExpectedExclude) > 0 && !c.DefaultErrors {
		return fmt.Errorf("--ne-exclude can only be used with --std-errors")
	}

	// Add default error patterns if --std-errors is specified
	if c.DefaultErrors {
		// Start with all default patterns
		patterns := make([]string, len(commonErrorPatterns))
		copy(patterns, commonErrorPatterns)

		// Remove excluded patterns
		for _, exclude := range c.NotExpectedExclude {
			filtered := []string{}
			for _, pattern := range patterns {
				if pattern != exclude {
					filtered = append(filtered, pattern)
				}
			}
			patterns = filtered
		}

		// Add defaults (after exclusions) to not-expected patterns
		c.NotExpected = append(c.NotExpected, patterns...)
	}

	if len(c.Patterns) == 0 && len(c.NotExpected) == 0 {
		return fmt.Errorf("expected at least one pattern via -e/--regexp or --ne")
	}

	// Check for conflicting patterns (same pattern in both -e and --ne)
	for _, expected := range c.Patterns {
		if slices.Contains(c.NotExpected, expected) {
			return fmt.Errorf("conflicting pattern '%s' found in both -e and --ne flags", expected)
		}
	}

	for _, p := range c.Patterns {
		if c.IgnoreCase {
			p = "(?i)" + p
		}
		c.compiled = append(c.compiled, regexp.MustCompile(p))
	}

	for _, p := range c.NotExpected {
		if c.IgnoreCase {
			p = "(?i)" + p
		}
		c.notExpectedCompiled = append(c.notExpectedCompiled, regexp.MustCompile(p))
	}

	if len(c.IgnoreMatching) > 0 && len(c.NotExpected) == 0 {
		return fmt.Errorf("--ignore-matching needs --ne or --std-errors")
	}
	for _, p := range c.IgnoreMatching {
		if c.IgnoreCase {
			p = "(?i)" + p
		}
		re, err := regexp.Compile(p)
		if err != nil {
			return fmt.Errorf("invalid --ignore-matching pattern: %w", err)
		}
		c.ignoreCompiled = append(c.ignoreCompiled, re)
	}

	c.highlighter = func(s string) string {
		if isatty.IsTerminal(os.Stdout.Fd()) {
			return "\x1b[32;1m" + s + "\x1b[0m"
		}
		return "( " + s + " )"
	}
	return nil
}

type match struct {
	Container string
	Text      string
}
