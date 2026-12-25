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

	"afterglow-judge-engine/internal/execution"
	"afterglow-judge-engine/internal/model"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type programExecutorFake struct {
	compileCalls  atomic.Int32
	compileResult execution.CompileResult
	compileErr    error

	runResult execution.RunResult
	runErr    error
	results   map[string]execution.RunResult
}

func newProgramExecutorFake() *programExecutorFake {
	return &programExecutorFake{
		compileResult: execution.CompileResult{Artifact: &execution.Artifact{Name: "program"}},
		runResult:     userOKRunResult(""),
	}
}

func (e *programExecutorFake) Compile(context.Context, execution.CompileRequest) (execution.CompileResult, error) {
	e.compileCalls.Add(1)
	return e.compileResult, e.compileErr
}

func (e *programExecutorFake) Run(_ context.Context, req execution.RunRequest) (execution.RunResult, error) {
	input, err := io.ReadAll(req.Stdin)
	if err != nil {
		return execution.RunResult{}, err
	}

	if result, ok := e.results[string(input)]; ok {
		return result, nil
	}
	return e.runResult, e.runErr
}

type fakeChecker struct {
	materializeErr   error
	prepared         fakePreparedChecker
	materializeCalls atomic.Int32
}

func (c *fakeChecker) Source(checkerChoice) (checkerSource, error) {
	c.materializeCalls.Add(1)
	if c.materializeErr != nil {
		return nil, c.materializeErr
	}
	return c, nil
}

func (c *fakeChecker) Compile(context.Context) (checkerCompilation, error) {
	return checkerCompilation{checker: &c.prepared, status: model.JudgeStatusOK}, nil
}

type checkerCall struct {
	input          string
	actualOutput   string
	expectedOutput string
}

type fakePreparedChecker struct {
	mu      sync.Mutex
	results map[string]checkerResult
	calls   []checkerCall
}

func (c *fakePreparedChecker) Check(
	_ context.Context,
	input string,
	actualOutput string,
	expectedOutput string,
) (checkerResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.calls = append(c.calls, checkerCall{
		input:          input,
		actualOutput:   actualOutput,
		expectedOutput: expectedOutput,
	})
	if result, ok := c.results[actualOutput]; ok {
		return result, nil
	}
	return checkerResult{Verdict: model.VerdictOK}, nil
}

func testFileSystem(files map[string][]byte) fstest.MapFS {
	fsys := make(fstest.MapFS, len(files))
	for name, data := range files {
		fsys[name] = &fstest.MapFile{Data: data}
	}
	return fsys
}

func userOKRunResult(stdout string) execution.RunResult {
	return execution.RunResult{ExitCode: 0, Stdout: stdout, Verdict: model.VerdictOK}
}

func newTestJudgeEngine(executor execution.Executor, checkerModule checker) *JudgeEngine {
	return newTestJudgeEngineWithExternalResources(executor, checkerModule, nil)
}

func newTestJudgeEngineWithExternalResources(
	executor execution.Executor,
	checkerModule checker,
	externalFS fs.FS,
) *JudgeEngine {
	if executor == nil {
		executor = newProgramExecutorFake()
	}
	if checkerModule == nil {
		checkerModule = &fakeChecker{}
	}
	return newJudgeEngine(executor, checkerModule, externalFS, 10)
}

func baseJudgeRequest(testCases ...model.JudgeTestCase) model.JudgeRequest {
	if len(testCases) == 0 {
		testCases = []model.JudgeTestCase{{InputText: "", ExpectedOutput: ""}}
	}
	return model.JudgeRequest{
		SourceCode:  "code",
		Language:    model.LanguageCPP,
		TimeLimit:   1000,
		MemoryLimit: 128,
		TestCases:   testCases,
	}
}

func judgeSuccessfully(t *testing.T, engine *JudgeEngine, req model.JudgeRequest) model.JudgeResult {
	t.Helper()

	result, err := engine.Judge(t.Context(), req)
	require.NoError(t, err)
	return result
}

func TestJudgeEngine_CompileError(t *testing.T) {
	executor := &programExecutorFake{compileResult: execution.CompileResult{Log: "compile failed"}}
	engine := newTestJudgeEngine(executor, nil)

	result := judgeSuccessfully(t, engine, baseJudgeRequest())

	assert.Equal(t, model.JudgeStatusCompileError, result.Status)
	assert.False(t, result.Compile.Succeeded)
	assert.Equal(t, "compile failed", result.Compile.Log)
	assert.Nil(t, result.CheckerCompile)
	assert.Empty(t, result.Cases)
}

func TestJudgeEngine_CompilerInfraError(t *testing.T) {
	executor := &programExecutorFake{compileErr: errors.New("boom")}
	engine := newTestJudgeEngine(executor, nil)

	result := judgeSuccessfully(t, engine, baseJudgeRequest())

	assert.Equal(t, model.JudgeStatusSystemError, result.Status)
	assert.False(t, result.Compile.Succeeded)
	assert.Contains(t, result.Compile.Log, "compile infrastructure error")
}

func TestJudgeEngine_MultipleTestCases_MixedResults(t *testing.T) {
	executor := newProgramExecutorFake()
	executor.results = map[string]execution.RunResult{
		"1\n": userOKRunResult("2\n"),
		"2\n": userOKRunResult("4\n"),
		"3\n": {Verdict: model.VerdictTLE, ExitCode: 124},
		"4\n": userOKRunResult("8\n"),
	}
	checkerModule := &fakeChecker{}
	checkerModule.prepared.results = map[string]checkerResult{
		"2\n": {Verdict: model.VerdictOK},
		"4\n": {Verdict: model.VerdictUKE, Message: "checker timed out"},
		"8\n": {Verdict: model.VerdictWA, Message: "4th lines differ"},
	}
	engine := newTestJudgeEngine(executor, checkerModule)

	result := judgeSuccessfully(t, engine, baseJudgeRequest(
		model.JudgeTestCase{InputText: "1\n", ExpectedOutput: "2\n"},
		model.JudgeTestCase{InputText: "2\n", ExpectedOutput: "4\n"},
		model.JudgeTestCase{InputText: "3\n", ExpectedOutput: "6\n"},
		model.JudgeTestCase{InputText: "4\n", ExpectedOutput: "16\n"},
	))

	require.Len(t, result.Cases, 4)
	assert.Equal(t, model.VerdictOK, result.Cases[0].Verdict)
	assert.Equal(t, model.VerdictUKE, result.Cases[1].Verdict)
	assert.Equal(t, "checker timed out", result.Cases[1].ExtraInfo)
	assert.Equal(t, model.VerdictTLE, result.Cases[2].Verdict)
	assert.Equal(t, model.VerdictWA, result.Cases[3].Verdict)
	assert.Equal(t, "4th lines differ", result.Cases[3].ExtraInfo)
	assert.Equal(t, model.JudgeStatusSystemError, result.Status)
	require.NotNil(t, result.CheckerCompile)
	assert.True(t, result.CheckerCompile.Succeeded)
}

func TestJudgeEngine_InlineCheckerCompileInfrastructureErrorReturnsNoCaseResults(t *testing.T) {
	executor := &checkerExecutorFake{compileErr: errors.New("compiler unavailable")}
	engine := newTestJudgeEngine(nil, newUnitChecker(t, executor, nil))
	req := baseJudgeRequest()
	req.CheckerSourceCode = testCheckerSource

	result := judgeSuccessfully(t, engine, req)

	assert.Equal(t, model.JudgeStatusSystemError, result.Status)
	assert.True(t, result.Compile.Succeeded)
	assert.Nil(t, result.CheckerCompile)
	assert.Empty(t, result.Cases)
}

func TestJudgeEngine_CheckerCompileFailureClassifiedBySource(t *testing.T) {
	externalFS := testFileSystem(map[string][]byte{"custom.cpp": []byte("invalid checker source")})
	tests := []struct {
		name       string
		checker    string
		source     string
		wantStatus model.JudgeStatus
	}{
		{name: "builtin", wantStatus: model.JudgeStatusSystemError},
		{name: "external", checker: "external:custom.cpp", wantStatus: model.JudgeStatusSystemError},
		{name: "inline", source: "invalid checker source", wantStatus: model.JudgeStatusCheckerCompileError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			executor := &checkerExecutorFake{compileResult: execution.CompileResult{Log: "syntax error"}}
			engine := newTestJudgeEngine(nil, newUnitChecker(t, executor, externalFS))
			req := baseJudgeRequest()
			req.Checker, req.CheckerSourceCode = tt.checker, tt.source

			result := judgeSuccessfully(t, engine, req)

			assert.Equal(t, tt.wantStatus, result.Status)
			assert.True(t, result.Compile.Succeeded)
			require.NotNil(t, result.CheckerCompile)
			assert.False(t, result.CheckerCompile.Succeeded)
			assert.Equal(t, "syntax error", result.CheckerCompile.Log)
			assert.Empty(t, result.Cases)
		})
	}
}

func TestJudgeEngine_SharedCheckerArtifactPreservesFailureAttribution(t *testing.T) {
	externalFS := testFileSystem(map[string][]byte{"custom.cpp": []byte(testCheckerSource)})
	executor := &checkerExecutorFake{
		compileResult: successfulCheckerCompile(),
		runResult:     execution.RunResult{Verdict: model.VerdictTLE, ExtraInfo: "checker timed out"},
	}
	engine := newTestJudgeEngine(nil, newUnitChecker(t, executor, externalFS))

	tests := []struct {
		name        string
		checker     string
		source      string
		wantStatus  model.JudgeStatus
		wantVerdict model.Verdict
	}{
		{name: "builtin", wantStatus: model.JudgeStatusSystemError, wantVerdict: model.VerdictUKE},
		{
			name:        "inline",
			source:      testCheckerSource,
			wantStatus:  model.JudgeStatusCheckerExecutionError,
			wantVerdict: model.VerdictCheckerExecutionError,
		},
		{
			name:        "external",
			checker:     "external:custom.cpp",
			wantStatus:  model.JudgeStatusSystemError,
			wantVerdict: model.VerdictUKE,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := baseJudgeRequest()
			req.Checker, req.CheckerSourceCode = tt.checker, tt.source
			result := judgeSuccessfully(t, engine, req)

			assert.Equal(t, tt.wantStatus, result.Status)
			require.Len(t, result.Cases, 1)
			assert.Equal(t, tt.wantVerdict, result.Cases[0].Verdict)
			assert.Equal(t, "checker timed out", result.Cases[0].ExtraInfo)
			assert.Len(t, executor.compileRequests, 1)
		})
	}
}

func TestJudgeEngine_TestDataMaterializeFailureRejectsBeforeCompile(t *testing.T) {
	executor := newProgramExecutorFake()
	externalFS := testFileSystem(map[string][]byte{"test.in": []byte("input")})
	engine := newTestJudgeEngineWithExternalResources(executor, nil, externalFS)

	result, err := engine.Judge(t.Context(), baseJudgeRequest(
		model.JudgeTestCase{ExpectedOutput: "output"},
		model.JudgeTestCase{InputFile: "test.in", ExpectedOutputFile: "test.out"},
	))

	require.ErrorContains(t, err, `testcases[1]: expectedOutputFile "test.out" is not available`)
	assert.Zero(t, result)
	assert.Zero(t, executor.compileCalls.Load())
}

func TestJudgeEngine_RejectsUnmaterializableRequest(t *testing.T) {
	tests := []struct {
		name           string
		req            model.JudgeRequest
		materializeErr error
		externalFS     fs.FS
		wantErr        string
	}{
		{
			name:           "checker materialization error",
			req:            baseJudgeRequest(),
			materializeErr: errors.New("checker dependency missing"),
			wantErr:        "checker dependency missing",
		},
		{
			name: "external input requires resources",
			req: baseJudgeRequest(model.JudgeTestCase{
				InputFile:          "cases/1.in",
				ExpectedOutputFile: "cases/1.out",
			}),
			wantErr: `inputFile "cases/1.in" requires external resources`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkerModule := &fakeChecker{materializeErr: tt.materializeErr}
			engine := newTestJudgeEngineWithExternalResources(nil, checkerModule, tt.externalFS)

			result, err := engine.Judge(t.Context(), tt.req)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Zero(t, result)
		})
	}
}

func TestJudgeEngine_RejectsMalformedRequest(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*model.JudgeRequest)
		wantErr string
	}{
		{name: "missing source", mutate: func(req *model.JudgeRequest) { req.SourceCode = "" }, wantErr: "sourceCode is required"},
		{name: "missing language", mutate: func(req *model.JudgeRequest) { req.Language = model.LanguageUnknown }, wantErr: "language is required"},
		{name: "unsupported language", mutate: func(req *model.JudgeRequest) { req.Language = model.Language("Rust") }, wantErr: "unsupported language"},
		{name: "named and inline checker", mutate: func(req *model.JudgeRequest) {
			req.Checker = "default"
			req.CheckerSourceCode = testCheckerSource
		}, wantErr: "checker and checkerSourceCode cannot be provided together"},
		{name: "blank inline checker", mutate: func(req *model.JudgeRequest) {
			req.CheckerSourceCode = " \n\t"
		}, wantErr: "checkerSourceCode must not be blank"},
		{name: "zero time limit", mutate: func(req *model.JudgeRequest) { req.TimeLimit = 0 }, wantErr: "timeLimit must be positive"},
		{name: "zero memory limit", mutate: func(req *model.JudgeRequest) { req.MemoryLimit = 0 }, wantErr: "memoryLimit must be positive"},
		{name: "missing testcases", mutate: func(req *model.JudgeRequest) { req.TestCases = nil }, wantErr: "testcases must not be empty"},
		{name: "too many testcases", mutate: func(req *model.JudgeRequest) { req.TestCases = make([]model.JudgeTestCase, maxTestCases+1) }, wantErr: "testcases must contain at most"},
		{name: "mixed testcase data", mutate: func(req *model.JudgeRequest) {
			req.TestCases = []model.JudgeTestCase{{InputText: "x", InputFile: "1.in", ExpectedOutputFile: "1.out"}}
		}, wantErr: "cannot mix text and file data"},
		{name: "incomplete file pair", mutate: func(req *model.JudgeRequest) { req.TestCases = []model.JudgeTestCase{{InputFile: "1.in"}} }, wantErr: "must be provided together"},
		{name: "invalid input file path", mutate: func(req *model.JudgeRequest) {
			req.TestCases = []model.JudgeTestCase{{InputFile: "../1.in", ExpectedOutputFile: "1.out"}}
		}, wantErr: "inputFile must be a valid relative path"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := baseJudgeRequest()
			tt.mutate(&req)
			engine := newTestJudgeEngine(nil, nil)

			result, err := engine.Judge(t.Context(), req)
			assert.Zero(t, result)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestJudgeEngine_UserRuntimeErrorSkipsChecker(t *testing.T) {
	executor := newProgramExecutorFake()
	executor.runResult = execution.RunResult{Verdict: model.VerdictTLE, ExitCode: 124}
	checkerModule := &fakeChecker{}
	engine := newTestJudgeEngine(executor, checkerModule)

	result := judgeSuccessfully(t, engine, baseJudgeRequest(model.JudgeTestCase{}))

	require.Len(t, result.Cases, 1)
	assert.Equal(t, model.VerdictTLE, result.Cases[0].Verdict)
	assert.Empty(t, checkerModule.prepared.calls)
}

func TestJudgeEngine_UserRunInfrastructureErrorMarksCaseUnknown(t *testing.T) {
	executor := newProgramExecutorFake()
	executor.runErr = errors.New("sandbox unavailable")
	checkerModule := &fakeChecker{}
	engine := newTestJudgeEngine(executor, checkerModule)

	result := judgeSuccessfully(t, engine, baseJudgeRequest(model.JudgeTestCase{}))

	require.Len(t, result.Cases, 1)
	assert.Equal(t, model.VerdictUKE, result.Cases[0].Verdict)
	assert.Contains(t, result.Cases[0].ExtraInfo, "infrastructure error: sandbox unavailable")
	assert.Empty(t, checkerModule.prepared.calls)
}

func TestJudgeEngine_InlineCheckerInfrastructureErrorRemainsSystemError(t *testing.T) {
	executor := &checkerExecutorFake{compileResult: successfulCheckerCompile(), runErr: errors.New("sandbox boom")}
	engine := newTestJudgeEngine(nil, newUnitChecker(t, executor, nil))
	req := baseJudgeRequest()
	req.CheckerSourceCode = testCheckerSource

	result := judgeSuccessfully(t, engine, req)

	require.Len(t, result.Cases, 1)
	assert.Equal(t, model.VerdictUKE, result.Cases[0].Verdict)
	assert.Contains(t, result.Cases[0].ExtraInfo, "checker infrastructure error")
	assert.Equal(t, model.JudgeStatusSystemError, result.Status)
}

func TestAggregateStatus_SystemErrorTakesPriorityOverCheckerExecutionError(t *testing.T) {
	status := aggregateStatus([]model.JudgeCaseResult{
		{Verdict: model.VerdictCheckerExecutionError},
		{Verdict: model.VerdictUKE},
	})

	assert.Equal(t, model.JudgeStatusSystemError, status)
}

func TestJudgeEngine_MaterializesExternalTestCase(t *testing.T) {
	fakeResources := testFileSystem(map[string][]byte{
		"test.in":  []byte("input data"),
		"test.out": []byte("expected output"),
	})
	checkerModule := &fakeChecker{}
	executor := newProgramExecutorFake()
	executor.results = map[string]execution.RunResult{"input data": userOKRunResult("expected output")}
	engine := newTestJudgeEngineWithExternalResources(executor, checkerModule, fakeResources)
	req := baseJudgeRequest(model.JudgeTestCase{
		InputFile:          "test.in",
		ExpectedOutputFile: "test.out",
	})

	result := judgeSuccessfully(t, engine, req)

	assert.Equal(t, model.JudgeStatusOK, result.Status)
	assert.Equal(t, []checkerCall{{
		input:          "input data",
		actualOutput:   "expected output",
		expectedOutput: "expected output",
	}}, checkerModule.prepared.calls)
}
