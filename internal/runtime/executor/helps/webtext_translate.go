package helps

import (
	"context"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

// SkipCodexSpeedObservation keeps the records of this reporter out of the
// Codex speed tracker. The web text line runs on Codex OAuth credentials but
// its latency says nothing about the Codex Responses upstream.
func (r *UsageReporter) SkipCodexSpeedObservation() {
	if r != nil {
		r.skipCodexSpeed = true
	}
}

// NewClaudeInputTokenStateWithCount is NewClaudeInputTokenState with a
// precomputed input token count instead of an estimate from the original
// Claude request (web text line: the web message estimate is the only source).
func NewClaudeInputTokenStateWithCount(sourceFormat, upstreamFormat, responseFormat sdktranslator.Format, count int64) *ClaudeInputTokenState {
	state := NewClaudeInputTokenState(sourceFormat, upstreamFormat, responseFormat, nil)
	state.fixedCount = count
	state.hasFixedCount = true
	return state
}

// TranslateStreamEstimatedUsage translates a stream chunk like
// TranslateStreamWithClaudeInputTokens but does not add Responses usage
// details (reasoning_tokens/cached_tokens defaults): the web text line reports
// an o200k estimate and leaves unknown breakdowns out instead of reporting 0.
func TranslateStreamEstimatedUsage(
	ctx context.Context,
	upstreamFormat, responseFormat sdktranslator.Format,
	model string,
	originalRequestRawJSON, requestRawJSON, rawJSON []byte,
	param *any,
	state *ClaudeInputTokenState,
) [][]byte {
	chunks := sdktranslator.TranslateStream(ctx, upstreamFormat, responseFormat, model, originalRequestRawJSON, requestRawJSON, rawJSON, param)
	if state == nil {
		return chunks
	}
	return state.apply(ctx, chunks)
}
