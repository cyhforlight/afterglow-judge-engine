package service

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"afterglow-judge-engine/internal/execution"
	"afterglow-judge-engine/internal/model"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type checkerExecutorFake struct {
	mu              sync.Mutex
	compileRequests []execution.CompileRequest
	runs            []map[string]string

	compileResult   execution.CompileResult
	compileErr      error
	runResult       execution.RunResult
	runErr          error
	resultsByOutput map[string]execution.RunResult
}

func newCheckerExecutorFake() *checkerExecutorFake {
	return &checkerExecutorFake{
		compileResult: successfulCheckerCompile(),
		runResult:     execution.RunResult{Verdict: model.VerdictOK},
	}
}

type gatedCheckerExecutor struct {
	release       chan struct{}
	started       chan context.Context
	compileResult execution.CompileResult
	compileErr    error
	compileCount  atomic.Int32
}

func (e *checkerExecutorFake) Compile(
	_ context.Context,
	req execution.CompileRequest,
) (execution.CompileResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.compileRequests = append(e.compileRequests, req)
	return e.compileResult, e.compileErr
}

func (e *checkerExecutorFake) Run(
	_ context.Context,
	req execution.RunRequest,
) (execution.RunResult, error) {
	files := make(map[string]string, len(req.Files))
	for _, f := range req.Files {
		content, err := io.ReadAll(f.Content)
		if err != nil {
			return execution.RunResult{}, err
		}
		files[f.Name] = string(content)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.runs = append(e.runs, files)
	if result, ok := e.resultsByOutput[files[checkerOutputFileName]]; ok {
		return result, nil
	}
	return e.runResult, e.runErr
}

func (e *gatedCheckerExecutor) Compile(
	ctx context.Context,
	_ execution.CompileRequest,
) (execution.CompileResult, error) {
	if e.started != nil {
		e.started <- ctx
	}
	<-e.release
	e.compileCount.Add(1)
	return e.compileResult, e.compileErr
}

func (e *gatedCheckerExecutor) Run(
	context.Context,
	execution.RunRequest,
) (execution.RunResult, error) {
	return execution.RunResult{}, nil
}

func successfulCheckerCompile() execution.CompileResult {
	return execution.CompileResult{Artifact: &execution.Artifact{
		Name: checkerArtifactName,
		Data: []byte("checker binary"),
		Mode: 0o755,
	}}
}

const testCheckerSource = "checker source"

func checkerTestFS() fstest.MapFS {
	return testFileSystem(map[string][]byte{
		"checkers/default.cpp": []byte(testCheckerSource),
		testlibHeaderKey:       []byte("testlib header"),
	})
}

func newUnitChecker(t *testing.T, executor execution.Executor, externalFS fs.FS) *checkerEngine {
	t.Helper()

	checkerModule, err := newChecker(executor, checkerTestFS(), externalFS)
	require.NoError(t, err)
	return checkerModule
}

func sourceChecker(t *testing.T, checkerModule *checkerEngine, choice checkerChoice) *checkerSnapshot {
	t.Helper()

	src, err := checkerModule.Source(choice)
	require.NoError(t, err)
	return src
}

func TestResolveChecker(t *testing.T) {
	tests := []struct {
		name         string
		input        string
		inlineSource string
		wantKind     checkerKind
		wantValue    string
		wantErr      string
	}{
		{name: "empty selects default", input: "", wantKind: checkerBuiltin, wantValue: "default"},
		{name: "valid name", input: "ncmp", wantKind: checkerBuiltin, wantValue: "ncmp"},
		{name: "path rejected", input: "../ncmp.cpp", wantErr: "invalid path characters"},
		{
			name:      "valid external path",
			input:     "external:testcase-15/checker.cpp",
			wantKind:  checkerExternal,
			wantValue: "testcase-15/checker.cpp",
		},
		{
			name:         "inline source",
			inlineSource: "#include \"testlib.h\"\n",
			wantKind:     checkerInline,
			wantValue:    "#include \"testlib.h\"\n",
		},
		{
			name:         "named and inline checker conflict",
			input:        "default",
			inlineSource: "checker source",
			wantErr:      "cannot be provided together",
		},
		{name: "blank inline source", inlineSource: " \n\t", wantErr: "must not be blank"},
		{name: "path traversal rejected", input: "external:../etc/passwd", wantErr: "escapes resource root"},
		{name: "non-cpp rejected", input: "external:script.sh", wantErr: "must be a .cpp file"},
		{name: "empty path", input: "external:", wantErr: "external checker path is required"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			choice, err := resolveChecker(tt.input, tt.inlineSource)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantKind, choice.kind)
			assert.Equal(t, tt.wantValue, choice.value)
		})
	}
}

func TestCheckerEngine_Source(t *testing.T) {
	tests := []struct {
		name       string
		reference  string
		externalFS fs.FS
		wantErr    string
	}{
		{
			name:      "requested builtin missing",
			reference: "ncmp",
			wantErr:   `builtin checker "ncmp" is not available`,
		},
		{
			name:      "external resources not configured",
			reference: "external:custom.cpp",
			wantErr:   `external checker "custom.cpp" requires external resources`,
		},
		{
			name:       "external checker missing",
			reference:  "external:custom.cpp",
			externalFS: testFileSystem(nil),
			wantErr:    `external checker "custom.cpp" is not available`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			engine := &checkerEngine{bundledFS: checkerTestFS(), externalFS: tt.externalFS}
			choice, err := resolveChecker(tt.reference, "")
			require.NoError(t, err)
			_, err = engine.Source(choice)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestCheckerEngine_SourceInlineSource(t *testing.T) {
	const source = "  #include \"testlib.h\"\n"

	engine := &checkerEngine{}
	snapshot, err := engine.Source(checkerChoice{kind: checkerInline, value: source})
	require.NoError(t, err)

	assert.Equal(t, source, string(snapshot.source))
}

func TestCheckerPlan_CompileCachesOnlySuccessfulCompilations(t *testing.T) {
	tests := []struct {
		name             string
		output           execution.CompileResult
		compileErr       error
		wantSucceeded    bool
		wantLog          string
		wantErr          string
		wantCompileCalls int
	}{
		{
			name:             "successful compilation",
			output:           successfulCheckerCompile(),
			wantSucceeded:    true,
			wantCompileCalls: 1,
		},
		{
			name:             "compiler infrastructure error",
			compileErr:       errors.New("compiler unavailable"),
			wantErr:          "checker setup failed: compiler unavailable",
			wantCompileCalls: 2,
		},
		{
			name:             "compilation failed",
			output:           execution.CompileResult{Log: "syntax error"},
			wantLog:          "syntax error",
			wantCompileCalls: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			executor := &checkerExecutorFake{compileResult: tt.output, compileErr: tt.compileErr}
			checkerModule := newUnitChecker(t, executor, nil)

			for range 2 {
				plan := sourceChecker(t, checkerModule, checkerChoice{
					kind:  checkerBuiltin,
					value: defaultCheckerName,
				})
				preparation, err := plan.Compile(t.Context())
				if tt.wantErr != "" {
					require.ErrorContains(t, err, tt.wantErr)
					assert.Nil(t, preparation.checker)
					continue
				}
				require.NoError(t, err)
				assert.Equal(t, tt.wantSucceeded, preparation.compileResult().Succeeded)
				assert.Equal(t, tt.wantLog, preparation.log)
				if tt.wantSucceeded {
					assert.NotNil(t, preparation.checker)
				} else {
					assert.Nil(t, preparation.checker)
				}
			}

			assert.Len(t, executor.compileRequests, tt.wantCompileCalls)
		})
	}
}

func TestCheckerPlan_CompilePreservesDiagnosticsInCache(t *testing.T) {
	const warning = "warning: unused parameter\n"
	output := successfulCheckerCompile()
	output.Log = warning
	executor := &checkerExecutorFake{compileResult: output}
	checkerModule := newUnitChecker(t, executor, nil)
	for range 2 {
		plan := sourceChecker(t, checkerModule, checkerChoice{
			kind:  checkerBuiltin,
			value: defaultCheckerName,
		})
		preparation, err := plan.Compile(t.Context())
		require.NoError(t, err)
		assert.True(t, preparation.compileResult().Succeeded)
		assert.Equal(t, warning, preparation.log)
	}
	assert.Len(t, executor.compileRequests, 1)
}

func TestCheckerPlan_CompileWaitsForSharedResultAfterCancellation(t *testing.T) {
	tests := []struct {
		name   string
		result execution.CompileResult
		err    error
	}{
		{name: "success", result: successfulCheckerCompile()},
		{name: "compile failure", result: execution.CompileResult{Log: "invalid source"}},
		{name: "infrastructure failure", err: errors.New("compiler unavailable")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				started := make(chan context.Context, 1)
				executor := &gatedCheckerExecutor{
					release:       release,
					started:       started,
					compileResult: tt.result,
					compileErr:    tt.err,
				}
				checkerModule := newUnitChecker(t, executor, nil)
				firstPlan := sourceChecker(t, checkerModule, checkerChoice{kind: checkerBuiltin, value: defaultCheckerName})
				secondPlan := sourceChecker(t, checkerModule, checkerChoice{kind: checkerInline, value: testCheckerSource})

				type result struct {
					compilation checkerCompilation
					err         error
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				firstResult := make(chan result, 1)
				go func() {
					compilation, err := firstPlan.Compile(ctx)
					firstResult <- result{compilation, err}
				}()

				compileCtx := <-started
				deadline, ok := compileCtx.Deadline()
				assert.True(t, ok)
				assert.Equal(t, 90*time.Second, time.Until(deadline))

				secondResult := make(chan result, 1)
				go func() {
					compilation, err := secondPlan.Compile(t.Context())
					secondResult <- result{compilation, err}
				}()
				synctest.Wait()

				cancel()
				synctest.Wait()
				assert.Empty(t, firstResult, "cancelled caller must wait for compilation and cleanup")
				assert.Empty(t, secondResult, "concurrent caller must wait for the same compilation")
				compileErr := compileCtx.Err()

				close(release)
				synctest.Wait()
				require.NoError(t, compileErr)
				builtin, inline := <-firstResult, <-secondResult
				if tt.err == nil && tt.result.Artifact == nil {
					assert.Equal(t, model.JudgeStatusSystemError, builtin.compilation.status)
					assert.Equal(t, model.JudgeStatusCheckerCompileError, inline.compilation.status)
				}
				for _, got := range []result{builtin, inline} {
					if tt.err != nil {
						require.ErrorIs(t, got.err, tt.err)
						continue
					}
					require.NoError(t, got.err)
					assert.Equal(t, model.CompileResult{
						Succeeded: tt.result.Artifact != nil,
						Log:       tt.result.Log,
					}, got.compilation.compileResult())
				}
				assert.Equal(t, int32(1), executor.compileCount.Load())
			})
		})
	}
}

func TestCheckerPlan_CompileUsesCapturedSource(t *testing.T) {
	const (
		originalSource = "original source"
		updatedSource  = "updated source"
	)

	externalFS := testFileSystem(map[string][]byte{"custom.cpp": []byte(originalSource)})
	executor := &checkerExecutorFake{compileResult: successfulCheckerCompile()}
	checkerModule := newUnitChecker(t, executor, externalFS)
	choice := checkerChoice{kind: checkerExternal, value: "custom.cpp"}
	originalPlan := sourceChecker(t, checkerModule, choice)
	externalFS["custom.cpp"] = &fstest.MapFile{Data: []byte(updatedSource)}
	updatedPlan := sourceChecker(t, checkerModule, choice)

	delete(externalFS, "custom.cpp")

	_, err := originalPlan.Compile(t.Context())
	require.NoError(t, err)
	_, err = updatedPlan.Compile(t.Context())
	require.NoError(t, err)
	require.Len(t, executor.compileRequests, 2)
	for i, want := range []string{originalSource, updatedSource} {
		require.NotEmpty(t, executor.compileRequests[i].Files)
		content, err := io.ReadAll(executor.compileRequests[i].Files[0].Content)
		require.NoError(t, err)
		assert.Equal(t, want, string(content))
	}
}

func TestCompiledChecker_Check(t *testing.T) {
	tests := []struct {
		name        string
		runResult   execution.RunResult
		wantVerdict model.Verdict
		wantMessage string
	}{
		{
			name:        "accepted with stderr message",
			runResult:   execution.RunResult{Verdict: model.VerdictOK, ExitCode: 0, Stderr: " accepted "},
			wantVerdict: model.VerdictOK,
			wantMessage: "accepted",
		},
		{
			name:        "wrong answer exit one",
			runResult:   execution.RunResult{Verdict: model.VerdictRE, ExitCode: 1, Stdout: "wrong"},
			wantVerdict: model.VerdictWA,
			wantMessage: "wrong",
		},
		{
			name:        "wrong answer exit two",
			runResult:   execution.RunResult{Verdict: model.VerdictRE, ExitCode: 2, ExtraInfo: "presentation"},
			wantVerdict: model.VerdictWA,
			wantMessage: "presentation",
		},
		{
			name:        "silent wrong answer",
			runResult:   execution.RunResult{Verdict: model.VerdictRE, ExitCode: 1},
			wantVerdict: model.VerdictWA,
			wantMessage: "checker reported wrong answer",
		},
		{
			name:        "sandbox timeout",
			runResult:   execution.RunResult{Verdict: model.VerdictTLE, ExitCode: 0, Stderr: "timed out"},
			wantVerdict: model.VerdictUKE,
			wantMessage: "timed out",
		},
		{
			name:        "nonzero protocol exit",
			runResult:   execution.RunResult{Verdict: model.VerdictRE, ExitCode: 3},
			wantVerdict: model.VerdictUKE,
			wantMessage: "checker execution failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			executor := &checkerExecutorFake{runResult: tt.runResult}
			prepared := &compiledChecker{
				failureVerdict: model.VerdictUKE,
				executor:       executor,
				artifact:       execution.Artifact{Name: checkerArtifactName, Data: []byte("binary"), Mode: 0o755},
			}

			result, err := prepared.Check(t.Context(), "input", "actual", "expected")
			require.NoError(t, err)
			assert.Equal(t, tt.wantVerdict, result.Verdict)
			assert.Equal(t, tt.wantMessage, result.Message)
		})
	}
}
