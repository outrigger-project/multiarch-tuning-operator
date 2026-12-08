package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/openshift/multiarch-tuning-operator/hack/upgrade-automation/updater"
)

const testFailedStatus = "failed"

func TestValidateRepositoryModuleIdentity(t *testing.T) {
	root := cliFixture(t)
	setFakeGitStatus(t, "")
	if err := validateRepository(root); err != nil {
		t.Fatalf("validateRepository: %v", err)
	}
	oldModule := []byte("module example.com/other-operator\n\ngo 1.26.7\n")
	if err := os.WriteFile(filepath.Join(root, "go.mod"), oldModule, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateRepository(root); err == nil ||
		!strings.Contains(
			err.Error(),
			"expected repository module github.com/openshift/multiarch-tuning-operator",
		) {
		t.Fatalf("validateRepository: got %v, want wrong-repository error", err)
	}
}

func TestValidateRepositoryQuotedModulePath(t *testing.T) {
	root := cliFixture(t)
	setFakeGitStatus(t, "")
	goMod := "// repository identity\n" +
		"module \"github.com/openshift/multiarch-tuning-operator\" // module comment\n\ngo 1.26.7\n"
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateRepository(root); err != nil {
		t.Fatalf("validateRepository: rejecting valid quoted module path: %v", err)
	}
}

func TestFailedRunPreservesSuccessfulReport(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status string
		code   int
	}{
		{name: "precondition", status: "?? user-file\n", code: 1},
		{name: "execution", code: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := cliFixture(t)
			setFakeGitStatus(t, tt.status)
			success := []byte(`{"status":"completed"}`)
			path := filepath.Join(root, defaultReportPath)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, success, 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			args := []string{"--mode", "pin-both", "--go-bin", filepath.Join(root, "missing-compiler")}
			if code := execute(args, root, &stdout, &stderr); code != tt.code {
				t.Fatalf("execute: exit %d, stderr=%s", code, &stderr)
			}
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(got, success) {
				t.Fatalf("successful report overwritten: %s, %v", got, err)
			}
			data, err := os.ReadFile(path + ".failed")
			if err != nil {
				t.Fatalf("failure report missing: %v", err)
			}
			var report updater.Report
			if err := json.Unmarshal(data, &report); err != nil || report.Status != testFailedStatus {
				t.Fatalf("invalid failure report: %s, %v", data, err)
			}
		})
	}
}

func TestDefaultReportIsIgnored(t *testing.T) {
	cmd := exec.Command("git", "check-ignore", "--no-index", "--quiet", defaultReportPath)
	cmd.Dir = "../../../.."
	if err := cmd.Run(); err != nil {
		t.Fatalf("default report is not ignored: %v", err)
	}
}

func TestParseArgsKubernetesRelease(t *testing.T) {
	for _, mode := range []string{"both", "kubernetes-only"} {
		args := []string{"--mode", mode, "--k8s-release", "1.36.6"}
		if mode == "both" {
			args = append(args, "--go-target", "1.26.10")
		}
		got, err := parseArgs(args)
		if err != nil || got.policy.KubernetesRelease != "1.36.6" {
			t.Fatalf("parseArgs: %v, %v", got, err)
		}
	}
	for _, args := range [][]string{
		{"--mode", "go-only", "--go-target", "1.26.10", "--k8s-release", "1.36.6"},
		{"--mode", "pin-both", "--k8s-release", "1.36.6"},
		{"--mode", "kubernetes-only", "--k8s-release", "1.36"},
		{"--mode", "kubernetes-only", "--k8s-release", "1.36.6-beta.1"},
		{"--mode", "kubernetes-only", "--k8s-release", "1.036.6"},
	} {
		if _, err := parseArgs(args); err == nil {
			t.Fatalf("accepted invalid args %v", args)
		}
	}
}

func TestParseArgsAcceptsFourModes(t *testing.T) {
	tests := []struct {
		name string
		args []string
		mode updater.Mode
	}{
		{name: "pin both", args: []string{"--mode", "pin-both"}, mode: updater.ModePinBoth},
		{
			name: "Go only",
			args: []string{"--mode", "go-only", "--go-target", "1.26.8"},
			mode: updater.ModeGoOnly,
		},
		{
			name: "Kubernetes only",
			args: []string{"--mode", "kubernetes-only", "--k8s-target", "k8s.io/api=v0.36.6"},
			mode: updater.ModeKubernetesOnly,
		},
		{
			name: "both",
			args: []string{
				"--mode",
				"both",
				"--go-target",
				"1.26.8",
				"--k8s-target",
				"k8s.io/api=v0.36.6",
				"--k8s-target",
				"k8s.io/apimachinery=v0.36.6",
			},
			mode: updater.ModeBoth,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			options, err := parseArgs(tt.args)
			if err != nil {
				t.Fatalf("parseArgs() error = %v", err)
			}
			if options.policy.Mode != tt.mode {
				t.Fatalf("mode = %q, want %q", options.policy.Mode, tt.mode)
			}
		})
	}
}

func TestParseArgsDefaultsReportAndGoBinary(t *testing.T) {
	options, err := parseArgs([]string{"--mode", "pin-both"})
	if err != nil {
		t.Fatalf("parseArgs() error = %v", err)
	}
	if options.reportPath != defaultReportPath || options.goBinary != "go" {
		t.Fatalf(
			"defaults = report %q, Go %q; want %q and go",
			options.reportPath,
			options.goBinary,
			defaultReportPath,
		)
	}
}

func TestParseArgsRejectsMissingAndUnexpectedTargets(t *testing.T) {
	for _, args := range [][]string{
		{"--mode", "go-only"},
		{"--mode", "kubernetes-only"},
		{"--mode", "both", "--go-target", "1.26.8"},
		{"--mode", "pin-both", "--go-target", "1.26.8"},
	} {
		if _, err := parseArgs(args); err == nil {
			t.Fatalf("parseArgs(%v) error = nil, want invalid target combination", args)
		}
	}
}

func TestExecuteWritesFailureReportAndReturnsUpdaterExitCode(t *testing.T) {
	root := cliFixture(t)
	goBinary, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	setFakeGitStatus(t, "")
	var stdout, stderr bytes.Buffer
	code := execute(
		[]string{"--mode", "go-only", "--go-target", "1.26.8", "--go-bin", goBinary},
		root,
		&stdout,
		&stderr,
	)
	if code != 2 {
		t.Fatalf(
			"execute() exit = %d, want compiler mismatch exit 2; stderr=%s",
			code,
			stderr.String(),
		)
	}
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(defaultReportPath)))
	if err != nil {
		t.Fatalf("read default failure report: %v", err)
	}
	var report updater.Report
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if report.Status != testFailedStatus || !report.RolledBack || report.Failure == "" ||
		report.Baseline.GoDirective != "1.26.7" {
		t.Fatalf("failure report = %#v", report)
	}
	if len(report.Policy.KubernetesTargets) != 0 {
		t.Fatalf(
			"pin-both Kubernetes target map unexpectedly nonempty: %#v",
			report.Policy.KubernetesTargets,
		)
	}
}

func TestExecuteDirtyTreeReturnsPreconditionExitAndWritesReport(t *testing.T) {
	root := cliFixture(t)
	setFakeGitStatus(t, "?? user-file\n")
	var stdout, stderr bytes.Buffer
	code := execute([]string{"--mode", "pin-both"}, root, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("execute() exit = %d, want dirty tree exit 1", code)
	}
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(defaultReportPath)))
	if err != nil {
		t.Fatalf("read precondition report: %v", err)
	}
	var report updater.Report
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if report.Status != testFailedStatus || report.RolledBack || !bytes.Contains(data, []byte("clean")) {
		t.Fatalf("dirty-tree report = %s", data)
	}
}

func TestExecuteInvalidArgumentsReturnOneWithoutStartingUpdater(t *testing.T) {
	root := cliFixture(t)
	var stdout, stderr bytes.Buffer
	code := execute([]string{"--mode", "go-only"}, root, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("execute() exit = %d, want invalid argument exit 1", code)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(defaultReportPath))); !os.IsNotExist(
		err,
	) {
		t.Fatalf("invalid invocation wrote report: stat error = %v", err)
	}
}

func TestExecuteReportPublicationControlsDependencyCommit(t *testing.T) {
	goBinary, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	for _, failPublication := range []bool{false, true} {
		t.Run(fmt.Sprintf("publication failure=%t", failPublication), func(t *testing.T) {
			root := cliFixture(t)
			original := "module github.com/openshift/multiarch-tuning-operator\n\ngo " + strings.TrimPrefix(
				strings.Fields(runtime.Version())[0],
				"go",
			) + "\n"
			if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte(original), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "fixture.go"), []byte("package fixture\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(root, "vendor"), 0o700); err != nil {
				t.Fatal(err)
			}
			sentinel := filepath.Join(root, "vendor", "original")
			if err := os.WriteFile(sentinel, []byte("original vendor contents"), 0o600); err != nil {
				t.Fatal(err)
			}
			// The report path must stay within the repository root; a scratch
			// subdirectory of the fixture exercises publication failure the same way.
			reportPath := filepath.Join(root, "report.json")
			if failPublication {
				if err := os.Mkdir(reportPath, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			setFakeGitStatus(t, "")
			var stdout, stderr bytes.Buffer
			code := execute(
				[]string{"--mode", "pin-both", "--report", reportPath, "--go-bin", goBinary},
				root,
				&stdout,
				&stderr,
			)
			if failPublication {
				if code != 2 || !strings.Contains(stderr.String(), "publish report") {
					t.Fatalf("exit=%d stderr=%s, want publication failure", code, &stderr)
				}
				data, err := os.ReadFile(filepath.Join(root, "go.mod"))
				if err != nil || string(data) != original {
					t.Fatalf("go.mod not restored: %q, error=%v", data, err)
				}
				data, err = os.ReadFile(sentinel)
				if err != nil || string(data) != "original vendor contents" {
					t.Fatalf("vendor not restored: %q, error=%v", data, err)
				}
				if _, err := os.Stat(filepath.Join(root, "go.sum")); !os.IsNotExist(err) {
					t.Fatalf("unexpected go.sum after rollback: %v", err)
				}
				return
			}
			if code != 0 {
				t.Fatalf("exit=%d stderr=%s", code, &stderr)
			}
			data, err := os.ReadFile(reportPath)
			if err != nil {
				t.Fatal(err)
			}
			var report updater.Report
			if err := json.Unmarshal(data, &report); err != nil || report.Status != "completed" ||
				report.RolledBack {
				t.Fatalf("report=%s error=%v", data, err)
			}
			if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
				t.Fatalf("vendor regeneration not committed: %v", err)
			}
		})
	}
}

func TestLauncherUsesSelectedGoBinary(t *testing.T) {
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\nexit 42\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	selected := filepath.Join(bin, "selected compiler")
	if err := os.Symlink(realGo, selected); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, option := range [][]string{
		{"--go-bin", selected}, {"--go-bin=" + selected},
		{"-go-bin", selected}, {"-go-bin=" + selected},
	} {
		args := append([]string{"../../scripts/upgrade.sh", "--mode", "pin-both"}, option...)
		args = append(args, "--help")
		output, err := exec.Command("bash", args...).CombinedOutput()
		if err != nil || !bytes.Contains(output, []byte("Policy-driven Go dependency updater")) {
			t.Fatalf("launcher %v: error=%v output=%s", option, err, output)
		}
	}
	output, err := exec.Command("bash", "../../scripts/upgrade.sh", "--go-bin").CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 ||
		!bytes.Contains(output, []byte("--go-bin requires")) {
		t.Fatalf("missing compiler argument: error=%v output=%s", err, output)
	}
}

func cliFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	goMod := []byte("module github.com/openshift/multiarch-tuning-operator\n\ngo 1.26.7\n")
	if err := os.WriteFile(filepath.Join(root, "go.mod"), goMod, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Makefile"), []byte("all:\n\t@true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func setFakeGitStatus(t *testing.T, status string) {
	t.Helper()
	bin := t.TempDir()
	git := "#!/bin/sh\nprintf '%s' \"$MTO_GIT_STATUS\"\n"
	path := filepath.Join(bin, "git")
	if err := os.WriteFile(path, []byte(git), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MTO_GIT_STATUS", status)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestResolveReportPath(t *testing.T) {
	absoluteRoot, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name       string
		reportPath string
		want       string // empty means an error is expected
	}{
		{
			name:       "default relative path stays inside the root",
			reportPath: defaultReportPath,
			want:       filepath.Join(absoluteRoot, defaultReportPath),
		},
		{
			name:       "relative path with parent components that stay inside the root",
			reportPath: filepath.Join("_output", "..", "report.json"),
			want:       filepath.Join(absoluteRoot, "report.json"),
		},
		{
			name:       "absolute path inside the root",
			reportPath: filepath.Join(absoluteRoot, "reports", "report.json"),
			want:       filepath.Join(absoluteRoot, "reports", "report.json"),
		},
		{
			name:       "relative path escaping the root",
			reportPath: filepath.Join("..", "report.json"),
		},
		{
			name:       "absolute path escaping the root through parent components",
			reportPath: filepath.Join(absoluteRoot, "..", "report.json"),
		},
		{
			name:       "absolute path outside the root",
			reportPath: filepath.Join(os.TempDir(), "report.json"),
		},
		{
			name:       "the repository root itself",
			reportPath: ".",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveReportPath(absoluteRoot, tt.reportPath)
			if tt.want == "" {
				if err == nil {
					t.Fatalf("resolveReportPath(%q) = %q, want error", tt.reportPath, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveReportPath(%q) failed: %v", tt.reportPath, err)
			}
			if got != tt.want {
				t.Fatalf("resolveReportPath(%q) = %q, want %q", tt.reportPath, got, tt.want)
			}
		})
	}
}

func TestResolveReportPathRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "reports")); err != nil {
		t.Fatal(err)
	}
	if path, err := resolveReportPath(root, filepath.Join("reports", "nested", "report.json")); err == nil {
		t.Fatalf("resolveReportPath() = %q, want rejection of symlinked parent outside root", path)
	}
}

func TestExecuteRejectsReportPathOutsideRepositoryRoot(t *testing.T) {
	root := cliFixture(t)
	var stdout, stderr bytes.Buffer
	code := execute(
		[]string{"--mode", "pin-both", "--report", filepath.Join("..", "escape.json")},
		root,
		&stdout,
		&stderr,
	)
	if code != 1 {
		t.Fatalf("execute() exit = %d, want 1; stderr=%s", code, &stderr)
	}
	if !strings.Contains(stderr.String(), "must stay within the repository root") {
		t.Fatalf("stderr = %s, want report path rejection", &stderr)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "escape.json")); !os.IsNotExist(err) {
		t.Fatalf("report escaped the repository root: %v", err)
	}
}
