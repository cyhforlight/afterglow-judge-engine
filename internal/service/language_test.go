package service

import (
	"testing"

	"afterglow-judge-engine/internal/execution"
	"afterglow-judge-engine/internal/model"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJudgeEngine_LanguageSpecificRuntimeErrors(t *testing.T) {
	tests := []struct {
		name        string
		language    model.Language
		stderr      string
		wantVerdict model.Verdict
	}{
		{
			name:        "Java out of memory becomes MLE",
			language:    model.LanguageJava,
			stderr:      "Exception in thread \"main\" java.lang.OutOfMemoryError: Java heap space",
			wantVerdict: model.VerdictMLE,
		},
		{
			name:        "ordinary Java exception stays RE",
			language:    model.LanguageJava,
			stderr:      "java.lang.NullPointerException",
			wantVerdict: model.VerdictRE,
		},
		{
			name:        "other languages are unchanged",
			language:    model.LanguageCPP,
			stderr:      "java.lang.OutOfMemoryError",
			wantVerdict: model.VerdictRE,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			executor := newProgramExecutorFake()
			executor.runResult = execution.RunResult{Verdict: model.VerdictRE, Stderr: tt.stderr}
			req := baseJudgeRequest()
			req.Language = tt.language

			result := judgeSuccessfully(t, newTestJudgeEngine(t, executor, nil, nil), req)

			require.Len(t, result.Cases, 1)
			assert.Equal(t, tt.wantVerdict, result.Cases[0].Verdict)
		})
	}
}
