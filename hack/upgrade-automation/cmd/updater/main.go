package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/mod/modfile"

	"github.com/openshift/multiarch-tuning-operator/hack/upgrade-automation/updater"
)

const defaultReportPath = "_output/dependency-upgrade-report.json"

const usage = `Policy-driven Go dependency updater

Usage:
  upgrade.sh --mode pin-both
  upgrade.sh --mode go-only --go-target 1.26.8
  upgrade.sh --mode kubernetes-only --k8s-target k8s.io/api=v0.36.6
  upgrade.sh --mode both --go-target 1.26.10 --k8s-release 1.36.6

Options:
  --mode         pin-both | go-only | kubernetes-only | both
  --go-target    exact Go patch version, required by go-only and both
  --k8s-release  Kubernetes release (1.N.P); preserve module majors, report unavailable versions
  --k8s-target   repeatable exact module=version Kubernetes target (overrides release target)
  --go-bin       Go compiler executable (default: go)
  --report       JSON report path, within the repository root (default: _output/dependency-upgrade-report.json)
`

type cliOptions struct {
	policy     updater.Policy
	goBinary   string
	reportPath string
}

type repeatedFlag []string

func (f *repeatedFlag) String() string { return strings.Join(*f, ",") }
func (f *repeatedFlag) Set(value string) error {
	*f = append(*f, value)
	return nil
}

func main() {
	os.Exit(execute(os.Args[1:], ".", os.Stdout, os.Stderr))
}

func parseArgs(args []string) (cliOptions, error) {
	flags := flag.NewFlagSet("upgrade.sh", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	mode := flags.String("mode", "", "dependency update policy")
	goTarget := flags.String("go-target", "", "exact Go patch version")
	k8sRelease := flags.String(
		"k8s-release",
		"",
		"Kubernetes release (1.N.P), preserving module majors",
	)
	goBinary := flags.String("go-bin", "go", "Go compiler executable")
	reportPath := flags.String("report", defaultReportPath, "JSON report path")
	var k8sTargets repeatedFlag
	flags.Var(&k8sTargets, "k8s-target", "exact Kubernetes module=version target (repeatable)")
	if err := flags.Parse(args); err != nil {
		return cliOptions{}, err
	}
	if flags.NArg() != 0 {
		return cliOptions{}, fmt.Errorf(
			"unexpected positional arguments: %s",
			strings.Join(flags.Args(), " "),
		)
	}
	policy, err := updater.ParsePolicy(*mode, *goTarget, *k8sRelease, k8sTargets)
	if err != nil {
		return cliOptions{}, err
	}
	return cliOptions{policy: policy, goBinary: *goBinary, reportPath: *reportPath}, nil
}

func execute(args []string, root string, stdout, stderr io.Writer) int {
	options, err := parseArgs(args)
	if errors.Is(err, flag.ErrHelp) {
		_, _ = fmt.Fprint(stdout, usage)
		return 0
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "invalid invocation: %v\n%s", err, usage)
		return 1
	}
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "invalid repository root: %v\n", err)
		return 1
	}
	reportPath, err := resolveReportPath(absoluteRoot, options.reportPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "invalid invocation: %v\n%s", err, usage)
		return 1
	}
	if err := validateRepository(absoluteRoot); err != nil {
		report := updater.Report{
			Status:  "failed",
			Policy:  options.policy,
			Failure: err.Error(),
			Modules: []updater.ModuleResult{},
		}
		if _, writeErr := writeFailureReport(reportPath, report); writeErr != nil {
			_, _ = fmt.Fprintf(stderr, "cannot write report: %v\n", writeErr)
		}
		_, _ = fmt.Fprintf(stderr, "precondition failed: %v\n", err)
		return updater.ExitCode(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	report, runErr := updater.Run(
		ctx,
		updater.Config{
			Root:       absoluteRoot,
			Policy:     options.policy,
			GoBinary:   options.goBinary,
			ReportPath: reportPath,
			Progress:   stderr,
		},
	)
	if runErr != nil {
		var writeErr error
		reportPath, writeErr = writeFailureReport(reportPath, report)
		if writeErr != nil {
			_, _ = fmt.Fprintf(
				stderr,
				"dependency update failed: %v\ncannot write report: %v\n",
				runErr,
				writeErr,
			)
			return 2
		}
	}
	_, _ = fmt.Fprintf(stdout, "status: %s\nreport: %s\n", report.Status, reportPath)
	if runErr != nil {
		_, _ = fmt.Fprintf(stderr, "dependency update failed: %s\n", runErr.Error())
		return updater.ExitCode(runErr)
	}
	return 0
}

func writeFailureReport(path string, report updater.Report) (string, error) {
	// Preserve previous reports; only successful runs replace the requested path.
	if _, err := os.Stat(path); err == nil {
		path += ".failed"
	}
	return path, updater.WriteReport(path, report)
}

// resolveReportPath resolves the report path against the repository root and rejects
// values that would place the report outside it. The report is published by renaming a
// temporary file into place, so confining the destination to the repository root keeps a
// mistyped --report value from renaming over unrelated files outside the checkout.
func resolveReportPath(root, reportPath string) (string, error) {
	root = filepath.Clean(root)
	if !filepath.IsAbs(reportPath) {
		reportPath = filepath.Join(root, reportPath)
	}
	reportPath = filepath.Clean(reportPath)
	invalidPath := func() (string, error) {
		return "", fmt.Errorf("report path %q must stay within the repository root %q", reportPath, root)
	}
	if !strings.HasPrefix(reportPath, root+string(filepath.Separator)) {
		return invalidPath()
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolve repository root: %w", err)
	}
	ancestor := filepath.Dir(reportPath)
	for {
		if _, err := os.Lstat(ancestor); err == nil {
			resolvedAncestor, err := filepath.EvalSymlinks(ancestor)
			if err != nil {
				return "", fmt.Errorf("resolve report directory: %w", err)
			}
			suffix, err := filepath.Rel(ancestor, reportPath)
			if err != nil {
				return "", err
			}
			rel, err := filepath.Rel(resolvedRoot, filepath.Join(resolvedAncestor, suffix))
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return invalidPath()
			}
			return reportPath, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("inspect report directory: %w", err)
		}
		ancestor = filepath.Dir(ancestor)
	}
}

func validateRepository(root string) error {
	goMod, err := os.ReadFile(
		filepath.Join(root, "go.mod"),
	) // #nosec G304 -- fixed filename under the maintainer-selected repository root.
	if err != nil {
		return &updater.PreconditionError{
			Err: fmt.Errorf("repository root must contain go.mod: %w", err),
		}
	}
	modulePath := modfile.ModulePath(goMod)
	if modulePath != "github.com/openshift/multiarch-tuning-operator" {
		return &updater.PreconditionError{
			Err: fmt.Errorf(
				"expected repository module github.com/openshift/multiarch-tuning-operator, found %q",
				modulePath,
			),
		}
	}
	if _, err := os.Stat(filepath.Join(root, "Makefile")); err != nil {
		return &updater.PreconditionError{
			Err: fmt.Errorf("repository root must contain Makefile: %w", err),
		}
	}
	command := exec.Command("git", "status", "--porcelain", "--untracked-files=all")
	command.Dir = root
	output, err := command.CombinedOutput()
	if err != nil {
		return &updater.PreconditionError{
			Err: fmt.Errorf(
				"check clean Git working tree: %w: %s",
				err,
				strings.TrimSpace(string(output)),
			),
		}
	}
	if len(strings.TrimSpace(string(output))) != 0 {
		return &updater.PreconditionError{
			Err: fmt.Errorf("working tree is not clean:\n%s", strings.TrimSpace(string(output))),
		}
	}
	return nil
}
