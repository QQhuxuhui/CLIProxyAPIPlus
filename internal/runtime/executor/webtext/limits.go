package webtext

import (
	"fmt"
	"sync"
	"unicode/utf8"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/tiktoken-go/tokenizer"
)

var (
	codecOnce sync.Once
	codec     tokenizer.Codec
	codecErr  error
)

// o200k returns the shared o200k_base codec. The codec builds its reverse
// vocabulary lazily and unsynchronized on the first Decode, so one Decode runs
// inside the once before the codec is shared; later Decode calls only read.
func o200k() (tokenizer.Codec, error) {
	codecOnce.Do(func() {
		enc, errGet := tokenizer.Get(tokenizer.O200kBase)
		if errGet != nil {
			codecErr = errGet
			return
		}
		if _, errDecode := enc.Decode(nil); errDecode != nil {
			codecErr = fmt.Errorf("webtext: tokenizer warm-up failed: %w", errDecode)
			return
		}
		codec = enc
	})
	return codec, codecErr
}

// maxTokenSegment bounds the text fed to the o200k encoder at once. BPE cost
// grows quadratically within one pre-token (a long run such as "xxxx..." or a
// CJK run without punctuation), so long texts are encoded in segments.
const maxTokenSegment = 512

// forEachTokenSegment calls fn for consecutive segments of s of at most
// maxTokenSegment bytes (or one rune). A segment ends at the last stable o200k
// piece boundary (stableBoundary) within the limit, where splitting does not
// change the encoding; only a run without such a boundary is cut at a rune
// boundary, which may count a few more tokens than one encoding (conservative
// for limits).
func forEachTokenSegment(s string, fn func(seg string) (bool, error)) error {
	for len(s) > maxTokenSegment {
		cut := nextSegmentCut(s)
		more, errSeg := fn(s[:cut])
		if errSeg != nil || !more {
			return errSeg
		}
		s = s[cut:]
	}
	if s == "" {
		return nil
	}
	_, errSeg := fn(s)
	return errSeg
}

// nextSegmentCut returns the end of the first segment of s (len(s) >
// maxTokenSegment): the last stable boundary at or before maxTokenSegment,
// else the last rune boundary there. It depends only on the first
// maxTokenSegment bytes and the rune that follows them.
func nextSegmentCut(s string) int {
	cut, last := 0, 0
	prev := rune(-1)
	for i, r := range s {
		if i > maxTokenSegment {
			break
		}
		if i > 0 {
			last = i
			if stableBoundary(prev, r) {
				cut = i
			}
		}
		prev = r
	}
	if cut == 0 {
		cut = last
	}
	if cut == 0 {
		cut = len(s)
	}
	return cut
}

// CountTokens counts o200k tokens of text, encoding long texts in bounded
// segments (forEachTokenSegment).
func CountTokens(text string) (int, error) {
	if text == "" {
		return 0, nil
	}
	enc, errCodec := o200k()
	if errCodec != nil {
		return 0, fmt.Errorf("webtext: tokenizer init failed: %w", errCodec)
	}
	total := 0
	errSeg := forEachTokenSegment(text, func(seg string) (bool, error) {
		n, errCount := enc.Count(seg)
		total += n
		return true, errCount
	})
	return total, errSeg
}

// Measure counts o200k tokens and Unicode characters over all texts.
func Measure(texts []string) (tokens int, chars int, err error) {
	for _, t := range texts {
		n, errCount := CountTokens(t)
		if errCount != nil {
			return 0, 0, errCount
		}
		tokens += n
		chars += utf8.RuneCountInString(t)
	}
	return tokens, chars, nil
}

// CheckLimits measures the final message texts and compares them with the
// candidate limits. It returns the o200k input token count of the texts
// really sent (the public usage count comes from Request.PublicTexts) and a
// context_length_exceeded gateway error when a limit is exceeded.
func CheckLimits(texts []string, candidate config.WebTextCandidate, gatewayStatus int) (int, error) {
	tokens, chars, errMeasure := Measure(texts)
	if errMeasure != nil {
		return 0, errMeasure
	}
	if limit := candidate.EffectiveContextLimit(); limit > 0 && tokens > limit {
		return tokens, NewContextLengthExceeded(gatewayStatus, fmt.Sprintf("%d tokens exceed the limit of %d", tokens, limit))
	}
	if maxChars := candidate.EffectiveMaxChars(); maxChars > 0 && chars > maxChars {
		return tokens, NewContextLengthExceeded(gatewayStatus, fmt.Sprintf("%d characters exceed the limit of %d", chars, maxChars))
	}
	return tokens, nil
}

// truncateToTokens returns the longest prefix of text within n o200k tokens,
// dropping an incomplete UTF-8 tail.
func truncateToTokens(text string, n int) (string, error) {
	enc, errCodec := o200k()
	if errCodec != nil {
		return "", errCodec
	}
	// Segments are encoded in order until more than n tokens are known; the
	// first n tokens decode to a prefix of text.
	var ids []uint
	errSeg := forEachTokenSegment(text, func(seg string) (bool, error) {
		segIDs, _, errEncode := enc.Encode(seg)
		ids = append(ids, segIDs...)
		return len(ids) <= n, errEncode
	})
	if errSeg != nil {
		return "", errSeg
	}
	if len(ids) <= n {
		return text, nil
	}
	decoded, errDecode := enc.Decode(ids[:n])
	if errDecode != nil {
		return "", errDecode
	}
	return trimInvalidUTF8Tail(decoded), nil
}

func trimInvalidUTF8Tail(s string) string {
	for len(s) > 0 {
		r, size := utf8.DecodeLastRuneInString(s)
		if r != utf8.RuneError || size > 1 {
			break
		}
		s = s[:len(s)-1]
	}
	return s
}
