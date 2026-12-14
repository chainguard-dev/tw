package kgrep

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/chainguard-dev/clog"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/kubectl/pkg/cmd/util"
	"k8s.io/kubectl/pkg/polymorphichelpers"
)

const (
	DefaultTimeout = 5 * time.Second
)

// Common error patterns for --std-errors flag
var commonErrorPatterns = []string{
	"ERROR",
	"FATAL",
	"FAIL",
	"Exception",
	"panic",
	"Traceback",
	"command not found",
	"NullPointerException",
	"RuntimeException",
	"TimeoutException",
	"OutOfMemoryError",
	"StackOverflow",
	"segmentation fault",
}

type cfg struct {
	Name               string
	Namespace          string
	Timeout            time.Duration
	IgnoreCase         bool
	Container          string
	Retry              int
	Patterns           []string
	NotExpected        []string
	NotExpectedExclude []string
	IgnoreMatching     []string
	InvertMatch        bool
	DefaultErrors      bool

	names               []string
	compiled            []*regexp.Regexp
	notExpectedCompiled []*regexp.Regexp
	ignoreCompiled      []*regexp.Regexp
	highlighter         func(string) string
}

func Command() *cobra.Command {
	cfg := &cfg{}

	cmd := &cobra.Command{
		Use:          "kgrep RESOURCE [PATTERN]",
		Short:        "Simple kubernetes pod grepping",
		Args:         cobra.MinimumNArgs(1),
		SilenceUsage: true,
		PreRunE: func(cmd *cobra.Command, args []string) error {
			return cfg.prerun(cmd.Context(), args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return cfg.Run(cmd)
		},
	}

	cmd.Flags().StringVarP(&cfg.Namespace, "namespace", "n", "default", "namespace to install the release into")
	cmd.Flags().DurationVarP(&cfg.Timeout, "timeout", "t", DefaultTimeout, "time to wait for logs to appear")
	cmd.Flags().IntVarP(&cfg.Retry, "retry", "r", 0, "number of times to retry a failed request")
	cmd.Flags().BoolVarP(&cfg.IgnoreCase, "ignore-case", "i", false, "toggle to ignore case for the match")
	cmd.Flags().StringVarP(&cfg.Container, "container", "c", "", "container to grep logs from (if not specified, will search in all)")
	cmd.Flags().StringArrayVarP(&cfg.Patterns, "regexp", "e", nil, "regular expression to match that must be present")
	cmd.Flags().StringArrayVar(&cfg.NotExpected, "ne", nil, "regular expression that must NOT be present")
	cmd.Flags().StringArrayVar(&cfg.NotExpectedExclude, "ne-exclude", nil, "exclude specific patterns from --std-errors (only works with --std-errors)")
	cmd.Flags().StringArrayVar(&cfg.IgnoreMatching, "ignore-matching", nil, "skip lines this regular expression matches (anywhere in the line) when checking --ne and --std-errors; fails if it matches no line")
	cmd.Flags().BoolVar(&cfg.DefaultErrors, "std-errors", false, fmt.Sprintf("check for %d standard error patterns", len(commonErrorPatterns)))
	cmd.Flags().BoolVarP(&cfg.InvertMatch, "invert-match", "v", false, "toggle to invert the match")

	return cmd
}

func (c *cfg) Run(cmd *cobra.Command) error {
	ctx := cmd.Context()

	l := clog.FromContext(ctx).With("resource", c.names, "namespace", c.Namespace)

	attempt := 0
	err := wait.ExponentialBackoffWithContext(ctx, wait.Backoff{
		Steps:    c.Retry + 1,
		Duration: c.Timeout,
		Factor:   1.0, // Keep backoff linear
	}, func(ctx context.Context) (bool, error) {
		attempt++

		if err := c.retryableRun(ctx); err != nil {
			l.ErrorContextf(ctx, "[%d/%d] failed to run kgrep: %v", attempt, c.Retry+1, err)
			return false, nil
		}

		l.InfoContext(ctx, "kgrep succeeded", "attempt", attempt, "timeout", c.Timeout)
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("kgrep failed after %d attempt(s)", attempt)
	}

	return nil
}

func (c *cfg) retryableRun(ctx context.Context) error {
	getter := genericclioptions.NewConfigFlags(false)

	infos, err := util.NewFactory(getter).NewBuilder().
		WithScheme(scheme.Scheme, scheme.Scheme.PrioritizedVersionsAllGroups()...).
		NamespaceParam(c.Namespace).
		DefaultNamespace().
		SingleResourceType().
		ResourceNames(c.names[0], c.names[1:]...).
		Do().Infos()
	if err != nil {
		return fmt.Errorf("failed to get infos: %v", err)
	}

	if len(infos) != 1 {
		return fmt.Errorf("expected 1 info, got %d", len(infos))
	}

	lopts := &corev1.PodLogOptions{}
	if c.Container != "" {
		lopts.Container = c.Container
	}
	lall := lopts.Container == ""

	reqs, err := polymorphichelpers.LogsForObjectFn(getter, infos[0].Object, lopts, 10*time.Second, lall)
	if err != nil {
		return fmt.Errorf("failed to get logs: %v", err)
	}

	s := newScan()
	for obj, req := range reqs {
		stream, err := req.Stream(ctx)
		if err != nil {
			return fmt.Errorf("failed to stream logs: %v", err)
		}
		defer stream.Close()

		scanner := bufio.NewScanner(stream)
		for scanner.Scan() {
			c.scanLine(s, obj.Name, obj.Namespace, scanner.Text())
		}
	}

	return c.report(ctx, s, infos[0].String())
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
func (c *cfg) scanLine(s *scan, name, namespace, line string) {
	for i, re := range c.compiled {
		if re.MatchString(line) {
			s.matches = append(s.matches, match{
				Name:      name,
				Namespace: namespace,
				Text:      re.ReplaceAllStringFunc(line, c.highlighter),
			})
			s.matchedPatterns[i] = true
		}
	}

	ignored := false
	for i, re := range c.ignoreCompiled {
		if re.MatchString(line) {
			s.ignoreMatched[i] = true
			ignored = true
		}
	}
	if ignored {
		s.ignored = append(s.ignored, match{Name: name, Namespace: namespace, Text: line})
		return
	}

	for _, re := range c.notExpectedCompiled {
		if re.MatchString(line) {
			s.notExpected = append(s.notExpected, match{
				Name:      name,
				Namespace: namespace,
				Text:      re.ReplaceAllStringFunc(line, c.highlighter),
			})
		}
	}
}

// report logs what the scan of resource found and returns an error if the
// check failed.
func (c *cfg) report(ctx context.Context, s *scan, resource string) error {
	nmatches := len(s.matches)
	nNotExpected := len(s.notExpected)

	clog.InfoContextf(ctx, "found %d expected matches in %s", nmatches, resource)
	for i, m := range s.matches {
		clog.InfoContextf(ctx, "-- [%d/%d] expected in %s/%s: %s", i+1, nmatches, m.Name, m.Namespace, m.Text)
	}

	if nIgnored := len(s.ignored); nIgnored > 0 {
		clog.InfoContextf(ctx, "ignored %d lines in %s", nIgnored, resource)
		for i, m := range s.ignored {
			clog.InfoContextf(ctx, "-- [%d/%d] ignored in %s/%s: %s", i+1, nIgnored, m.Name, m.Namespace, m.Text)
		}
	}

	if nNotExpected > 0 {
		clog.InfoContextf(ctx, "found %d not-expected matches in %s", nNotExpected, resource)
		for i, m := range s.notExpected {
			clog.InfoContextf(ctx, "-- [%d/%d] not-expected in %s/%s: %s", i+1, nNotExpected, m.Name, m.Namespace, m.Text)
		}
	}

	if c.InvertMatch && nmatches > 0 {
		return fmt.Errorf("found %d unwanted matches in %s", nmatches, resource)
	}

	// Fail if any not-expected patterns were found
	if nNotExpected > 0 {
		return fmt.Errorf("found %d not-expected matches in %s", nNotExpected, resource)
	}

	// Check if all expected patterns were matched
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

func (c *cfg) prerun(_ context.Context, args []string) error {
	c.names = strings.Split(args[0], "/")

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

	// Compile expected patterns
	for _, p := range c.Patterns {
		if c.IgnoreCase {
			p = "(?i)" + p
		}
		c.compiled = append(c.compiled, regexp.MustCompile(p))
	}

	// Compile not-expected patterns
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
	Name      string
	Namespace string
	Text      string
}
