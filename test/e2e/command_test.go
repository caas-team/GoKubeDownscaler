//go:build e2e

package e2e

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// output is where the setup and cleanup write what they do: Ginkgo's output
// while the tests run.
var output io.Writer = os.Stderr

// progress writes a line with the time in front.
func progress(format string, args ...any) {
	fmt.Fprintf(output, "%s e2e: %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
}

// since is the time elapsed since start, rounded for reading.
func since(start time.Time) time.Duration {
	return time.Since(start).Round(time.Second)
}

func helm(args ...string) error {
	if args[0] != "repo" {
		args = append([]string{"--kube-context", k8s.context}, args...)
	}

	return command("helm", args...)
}

func command(name string, args ...string) error {
	return runCommand(exec.Command(name, args...))
}

// runCommand runs cmd, showing its output indented under the command
// line, and returns the output in the error when it fails.
func runCommand(cmd *exec.Cmd) error {
	var printed bytes.Buffer

	fmt.Fprintf(output, "         $ %s\n", strings.Join(cmd.Args, " "))

	live := &indentWriter{out: output, prefix: "         | "}
	both := io.MultiWriter(&printed, live)
	cmd.Stdout = both
	cmd.Stderr = both

	err := cmd.Run()

	live.flush()

	if err != nil {
		return fmt.Errorf("%s: %w\n%s", strings.Join(cmd.Args, " "), err, printed.String())
	}

	return nil
}

// indentWriter writes each complete line it receives to out with a prefix.
type indentWriter struct {
	mu      sync.Mutex
	out     io.Writer
	prefix  string
	pending []byte
}

func (w *indentWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.pending = append(w.pending, p...)

	for {
		i := bytes.IndexByte(w.pending, '\n')
		if i < 0 {
			break
		}

		fmt.Fprintf(w.out, "%s%s\n", w.prefix, bytes.TrimRight(w.pending[:i], "\r"))
		w.pending = w.pending[i+1:]
	}

	return len(p), nil
}

// flush writes a last line that did not end in a newline.
func (w *indentWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()

	if len(w.pending) > 0 {
		fmt.Fprintf(w.out, "%s%s\n", w.prefix, w.pending)
		w.pending = nil
	}
}
