//go:build unix

package tanuki

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// fakeDocker stands in for docker: it reports a running container and prints
// what each command run in it was given, as "args|stdin".
const fakeDocker = `#!/bin/sh
case "$*" in
"compose version") exit 0 ;;
"compose ps -q tanuki") echo running ;;
*) shift 5; printf '%s|%s\n' "$*" "$(cat)"; case "$*" in *missing*) exit 1 ;; esac ;;
esac
`

const (
	verifyCmd  = "verify"
	reportName = "report.md"
)

// runWrapper runs ./tanuki in a directory holding report.md and other.md.
func runWrapper(t *testing.T, stdin func(dir string) *os.File, args ...string) (out string, code int) {
	t.Helper()

	wrapper, err := filepath.Abs("../../tanuki")
	if err != nil {
		t.Fatal(err)
	}

	bin, dir := t.TempDir(), t.TempDir()

	//nolint:gosec // G306: a stand-in for docker has to be executable.
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(fakeDocker), 0o700); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{reportName, "other.md"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("body of "+name), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	//nolint:gosec // G204: the repository's own wrapper, with arguments from this file.
	cmd := exec.CommandContext(t.Context(), "sh", append([]string{wrapper}, args...)...)
	cmd.Dir = dir

	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))

	if stdin != nil {
		f := stdin(dir)
		defer func() { _ = f.Close() }()

		cmd.Stdin = f
	}

	data, err := cmd.CombinedOutput()

	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("running the wrapper: %v", err)
	}

	return string(data), cmd.ProcessState.ExitCode()
}

func reportFile(dir string) *os.File {
	f, _ := os.Open(filepath.Join(dir, reportName))
	return f
}

func pipeHolding(text string) func(string) *os.File {
	return func(string) *os.File {
		r, w, _ := os.Pipe()
		_, _ = w.WriteString(text)
		_ = w.Close()

		return r
	}
}

// TestWrapperSendsHostFilesIn: the container cannot see the host's files, and
// inside it every stdin is a pipe. "./tanuki verify < report.md" therefore
// checked the mapping table and exited 0 without reading the report.
func TestWrapperSendsHostFilesIn(t *testing.T) {
	tests := []struct {
		name  string
		stdin func(string) *os.File
		args  []string
		want  string
		code  int
	}{
		{"bare verify", nil, []string{verifyCmd}, "verify|\n", 0},
		{"redirected file", reportFile, []string{verifyCmd}, "verify -|body of report.md\n", 0},
		{"pipe with a dash", pipeHolding("piped"), []string{verifyCmd, "-"}, "verify -|piped\n", 0},
		{
			"named files", nil,
			[]string{verifyCmd, reportName, "other.md"},
			"report.md:\nverify -|body of report.md\nother.md:\nverify -|body of other.md\n", 0,
		},
		{
			"a failure is not hidden by a later file", nil,
			[]string{verifyCmd, "missing.md", reportName},
			"verify missing.md|\nreport.md:\nverify -|body of report.md\n", 1,
		},
		{"import", nil, []string{"import", reportName}, "import -|body of report.md\n", 0},
		{"anything else", nil, []string{"add", "a b", "c"}, "add a b c|\n", 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, code := runWrapper(t, tt.stdin, tt.args...)
			if out != tt.want || code != tt.code {
				t.Errorf("got exit %d and %q, want exit %d and %q", code, out, tt.code, tt.want)
			}
		})
	}
}

// socketStdin is what Node's child_process gives a command it runs.
func socketStdin(string) *os.File {
	fds, _ := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	_ = unix.Close(fds[1])

	return os.NewFile(uintptr(fds[0]), "socket")
}

func TestWrapperRefusesUnmarkedInput(t *testing.T) {
	for name, stdin := range map[string]func(string) *os.File{
		"pipe": pipeHolding("acme.com"), "socket": socketStdin,
	} {
		out, code := runWrapper(t, stdin, verifyCmd)
		if code != 2 || !strings.Contains(out, "verify -") {
			t.Errorf("%s: exit %d, want 2 with a hint at \"verify -\": %s", name, code, out)
		}
	}
}
