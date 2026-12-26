package execx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const DefaultTimeout = 15 * time.Second

// Result captures the outcome of running an external command.
type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
	Err      error
}

// Runner executes fixed binaries with explicit argument arrays (never via a shell).
type Runner interface {
	Run(ctx context.Context, bin string, args ...string) Result
}

// OSRunner executes commands on the local Linux host using trusted binary paths.
type OSRunner struct {
	Timeout     time.Duration
	TrustedDirs []string
}

// NewOSRunner returns an OSRunner with safe defaults.
func NewOSRunner() *OSRunner {
	return &OSRunner{
		Timeout:     DefaultTimeout,
		TrustedDirs: []string{"/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin"},
	}
}

// Run resolves bin within TrustedDirs (or accepts an absolute path) and executes it with a timeout.
func (r *OSRunner) Run(ctx context.Context, bin string, args ...string) Result {
	resolved, err := r.resolveBin(bin)
	if err != nil {
		return Result{ExitCode: -1, Err: err}
	}

	timeout := r.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, resolved, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = cmd.Run()
	res := Result{
		Stdout: stdout.String(),
		Stderr: stderr.String(),
		Err:    err,
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
		}
	}
	return res
}

func (r *OSRunner) resolveBin(bin string) (string, error) {
	if bin == "" || strings.ContainsAny(bin, " \t\r\n") {
		return "", fmt.Errorf("invalid executable name %q", bin)
	}
	if filepath.IsAbs(bin) {
		return bin, nil
	}
	if strings.Contains(bin, "/") {
		return "", fmt.Errorf("relative executable path %q is not allowed", bin)
	}
	for _, dir := range r.TrustedDirs {
		cand := filepath.Join(dir, bin)
		if p, err := exec.LookPath(cand); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("executable %q not found in trusted directories: %w", bin, exec.ErrNotFound)
}

// Invocation records one command call made against a FakeRunner.
type Invocation struct {
	Bin  string
	Args []string
}

// FakeRunner is a deterministic in-memory Runner for unit and fixture tests.
type FakeRunner struct {
	mu        sync.Mutex
	Responses map[string]Result
	Handler   func(bin string, args ...string) (Result, bool)
	Calls     []Invocation
}

// NewFakeRunner creates a FakeRunner with an initialized response map.
func NewFakeRunner() *FakeRunner {
	return &FakeRunner{
		Responses: make(map[string]Result),
	}
}

// Stub registers a canned response for a given binary and exact argument list.
func (f *FakeRunner) Stub(bin string, args []string, res Result) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Responses == nil {
		f.Responses = make(map[string]Result)
	}
	f.Responses[Key(bin, args...)] = res
}

// Key formats the canonical lookup key for FakeRunner.Responses.
func Key(bin string, args ...string) string {
	if len(args) == 0 {
		return bin
	}
	return bin + " " + strings.Join(args, " ")
}

// Run records the invocation and returns the matching stubbed Result.
func (f *FakeRunner) Run(_ context.Context, bin string, args ...string) Result {
	f.mu.Lock()
	f.Calls = append(f.Calls, Invocation{
		Bin:  bin,
		Args: append([]string(nil), args...),
	})
	handler := f.Handler
	res, ok := f.Responses[Key(bin, args...)]
	f.mu.Unlock()

	if handler != nil {
		if hres, handled := handler(bin, args...); handled {
			return hres
		}
	}
	if ok {
		return res
	}
	return Result{
		ExitCode: 1,
		Stderr:   fmt.Sprintf("fake runner: unstubbed command: %s", Key(bin, args...)),
		Err:      fmt.Errorf("unstubbed command: %s", Key(bin, args...)),
	}
}
