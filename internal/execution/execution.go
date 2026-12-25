// Package execution compiles and runs programs in temporary container workspaces.
package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"afterglow-judge-engine/internal/model"
	"afterglow-judge-engine/internal/sandbox"

	"golang.org/x/sync/semaphore"
)

// Artifact is a file produced by a compilation.
type Artifact struct {
	Name string
	Data []byte
	Mode os.FileMode
}

// File describes a file whose content is read once when staging a compilation or run.
type File struct {
	Name    string
	Content io.Reader
	Mode    os.FileMode
}

// Limits defines resource constraints for a compilation or run.
type Limits = sandbox.ResourceLimits

// CompileLimits allows up to 1 MiB of compiler diagnostics.
func CompileLimits(cpuTimeMs, memoryMB int) Limits {
	return newLimits(cpuTimeMs, memoryMB, 1<<20)
}

// RunLimits allows up to 16 MiB of combined stdout and stderr.
func RunLimits(cpuTimeMs, memoryMB int) Limits {
	return newLimits(cpuTimeMs, memoryMB, 16<<20)
}

func newLimits(cpuTimeMs, memoryMB int, outputBytes int64) Limits {
	return Limits{
		CPUTimeMs:   cpuTimeMs,
		WallTimeMs:  3 * cpuTimeMs, // Bound blocked or sleeping processes even when CPU time stops advancing.
		MemoryMB:    memoryMB,
		OutputBytes: outputBytes,
	}
}

// CompileRequest describes one isolated compilation.
type CompileRequest struct {
	Files        []File
	ImageRef     string
	Command      []string
	ArtifactName string
	Limits       Limits
}

// CompileResult contains compiler diagnostics, execution failure reasons, and
// the optional compiled artifact.
// A nil artifact means compilation finished without a usable output.
type CompileResult struct {
	Log      string
	Artifact *Artifact
}

// RunRequest describes one isolated program execution.
type RunRequest struct {
	Artifact Artifact
	Files    []File
	ImageRef string
	Command  []string
	Stdin    io.Reader
	Limits   Limits
}

// RunResult contains the outcome of a sandboxed execution.
type RunResult struct {
	Verdict   model.Verdict
	ExitCode  int
	Stdout    string
	Stderr    string
	CPUTimeMs int
	MemoryMB  int
	ExtraInfo string
}

// maxCompileArtifactBytes caps a compiled file before it enters host memory.
const maxCompileArtifactBytes = 64 << 20

// Executor compiles and runs programs with shared container capacity.
type Executor interface {
	Compile(ctx context.Context, req CompileRequest) (CompileResult, error)
	Run(ctx context.Context, req RunRequest) (RunResult, error)
}

type sandboxExecutor interface {
	Execute(ctx context.Context, req sandbox.ExecuteRequest) (sandbox.ExecuteResult, error)
}

type executor struct {
	sandbox sandboxExecutor
	sem     *semaphore.Weighted
}

// NewExecutor creates a capacity-limited executor backed by a sandbox.
func NewExecutor(sb sandboxExecutor, maxConcurrent int) (Executor, error) {
	if maxConcurrent <= 0 {
		return nil, fmt.Errorf("max concurrent executions must be positive, got %d", maxConcurrent)
	}
	return &executor{
		sandbox: sb,
		sem:     semaphore.NewWeighted(int64(maxConcurrent)),
	}, nil
}

// Compile runs a compiler and collects its single declared artifact on success.
func (e *executor) Compile(ctx context.Context, req CompileRequest) (CompileResult, error) {
	return withWorkspace(ctx, e.sem, req.Files, func(ws *workspace) (CompileResult, error) {
		out, err := e.execute(ctx, sandbox.ExecuteRequest{
			ImageRef: req.ImageRef,
			Command:  req.Command,
			MountDir: &sandbox.Mount{HostPath: ws.dir(), ContainerPath: "/work"},
			Limits:   req.Limits,
		})
		if err != nil {
			return CompileResult{}, err
		}

		var result CompileResult
		if out.Verdict == model.VerdictOK && out.ExitCode == 0 && req.ArtifactName != "" {
			result, err = collectArtifact(ws, req.ArtifactName)
			if err != nil {
				return CompileResult{}, err
			}
		}
		result.Log = compileLog(out, result.Log)
		return result, nil
	})
}

// Run executes a compiled artifact in a read-only, seccomp-restricted workspace.
func (e *executor) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	files := make([]File, 1, len(req.Files)+1)
	files[0] = File{Name: req.Artifact.Name, Content: bytes.NewReader(req.Artifact.Data), Mode: req.Artifact.Mode}
	files = append(files, req.Files...)

	return withWorkspace(ctx, e.sem, files, func(ws *workspace) (RunResult, error) {
		return e.execute(ctx, sandbox.ExecuteRequest{
			ImageRef:      req.ImageRef,
			Command:       req.Command,
			MountDir:      &sandbox.Mount{HostPath: ws.dir(), ContainerPath: "/sandbox", ReadOnly: true},
			Stdin:         req.Stdin,
			Limits:        req.Limits,
			EnableSeccomp: true,
		})
	})
}

func withWorkspace[T any](
	ctx context.Context,
	sem *semaphore.Weighted,
	files []File,
	run func(*workspace) (T, error),
) (result T, err error) {
	if err := sem.Acquire(ctx, 1); err != nil {
		return result, err
	}
	defer sem.Release(1)

	ws, err := newWorkspace()
	if err != nil {
		return result, fmt.Errorf("create workspace: %w", err)
	}
	defer func() {
		err = errors.Join(err, ws.cleanup())
		if err != nil {
			var zero T
			result = zero
		}
	}()

	if err := ws.writeFiles(files); err != nil {
		return result, fmt.Errorf("write execution files: %w", err)
	}
	return run(ws)
}

func (e *executor) execute(ctx context.Context, req sandbox.ExecuteRequest) (RunResult, error) {
	out, err := e.sandbox.Execute(ctx, req)
	if err != nil {
		return RunResult{}, fmt.Errorf("sandbox execute: %w", err)
	}
	if out.Verdict == sandbox.VerdictUnknown {
		return RunResult{}, errors.New("sandbox execute returned unknown verdict")
	}
	return sandboxResultToRunResult(out), nil
}

func compileLog(result RunResult, artifactLog string) string {
	diagnostics := make([]string, 0, 3)
	for _, message := range []string{result.Stdout, result.Stderr, artifactLog} {
		if message != "" {
			diagnostics = append(diagnostics, message)
		}
	}
	switch result.Verdict {
	case model.VerdictTLE, model.VerdictMLE, model.VerdictOLE:
		diagnostics = append(diagnostics, result.ExtraInfo)
	}
	log := strings.Join(diagnostics, "\n")
	if result.Verdict == model.VerdictRE && strings.TrimSpace(log) == "" {
		log = fmt.Sprintf("compiler exited with code %d", result.ExitCode)
	}
	return log
}

// sandboxResultToRunResult translates the sandbox-internal verdict enum to the
// model-level verdict used by all layers above execution.
func sandboxResultToRunResult(r sandbox.ExecuteResult) RunResult {
	return RunResult{
		Verdict:   sandboxVerdictToModel(r.Verdict),
		ExitCode:  r.ExitCode,
		Stdout:    r.Stdout,
		Stderr:    r.Stderr,
		CPUTimeMs: r.CPUTimeMs,
		MemoryMB:  r.MemoryMB,
		ExtraInfo: r.ExtraInfo,
	}
}

func sandboxVerdictToModel(v sandbox.Verdict) model.Verdict {
	switch v {
	case sandbox.VerdictOK:
		return model.VerdictOK
	case sandbox.VerdictTLE:
		return model.VerdictTLE
	case sandbox.VerdictMLE:
		return model.VerdictMLE
	case sandbox.VerdictOLE:
		return model.VerdictOLE
	case sandbox.VerdictRE:
		return model.VerdictRE
	default:
		return model.VerdictUKE
	}
}

func collectArtifact(ws *workspace, name string) (CompileResult, error) {
	info, err := ws.stat(name)
	if err != nil {
		return CompileResult{}, fmt.Errorf("stat artifact %q: %w", name, err)
	}
	if !info.Mode().IsRegular() {
		return CompileResult{Log: fmt.Sprintf("compiled artifact %q is not a regular file", name)}, nil
	}
	if info.Size() > maxCompileArtifactBytes {
		return CompileResult{Log: fmt.Sprintf(
			"compiled artifact %q exceeds size limit (%d bytes > %d bytes)",
			name, info.Size(), maxCompileArtifactBytes,
		)}, nil
	}

	data, err := ws.readFile(name)
	if err != nil {
		return CompileResult{}, fmt.Errorf("read artifact %q: %w", name, err)
	}

	return CompileResult{Artifact: &Artifact{Name: name, Data: data, Mode: info.Mode().Perm()}}, nil
}
