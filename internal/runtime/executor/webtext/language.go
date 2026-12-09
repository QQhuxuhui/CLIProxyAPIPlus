package webtext

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Request language of the web text line (spec 4.2, R2-8). The upstream
// OAI-Language and Accept-Language follow the language the answer is
// expected in, chosen in this order:
//  1. an explicit instruction in the last real user message, from a closed
//     set of phrasings (Chinese, English, Japanese, Korean);
//  2. the script of the last real user natural-language text, only for
//     scripts that identify a language reliably: kana -> ja-JP, Hangul ->
//     ko-KR, Han characters >= 30% of the letters -> zh-CN;
//  3. otherwise (Latin or undetermined) the client's Accept-Language tag
//     with the highest q-weight;
//  4. en-US.

// defaultRequestLanguage is the language when nothing else decides.
const defaultRequestLanguage = "en-US"

// minLanguageLetters is the least number of letters a user text needs to
// take part in script detection.
const minLanguageLetters = 4

// explicitLanguageRes map explicit answer-language instructions to tags.
var explicitLanguageRes = []struct {
	tag string
	re  *regexp.Regexp
}{
	{"zh-CN", regexp.MustCompile(`(?i)用(中文|汉语|简体中文)(来)?(回答|回复|作答)|中文(回答|回复)|\b(answer|reply|respond|write)\b[^.!?\n]{0,30}\bin (chinese|mandarin)\b`)},
	{"en-US", regexp.MustCompile(`(?i)用(英文|英语)(来)?(回答|回复|作答)|(英文|英语)(回答|回复)|\b(answer|reply|respond|write)\b[^.!?\n]{0,30}\bin english\b`)},
	{"ja-JP", regexp.MustCompile(`(?i)用(日文|日语)(来)?(回答|回复|作答)|(日文|日语)(回答|回复)|日本語で(答え|回答|返信|返事)|\b(answer|reply|respond|write)\b[^.!?\n]{0,30}\bin japanese\b`)},
	{"ko-KR", regexp.MustCompile(`(?i)用(韩文|韩语)(来)?(回答|回复|作答)|(韩文|韩语)(回答|回复)|한국어로|\b(answer|reply|respond|write)\b[^.!?\n]{0,30}\bin korean\b`)},
}

// languageCodeRe removes fenced code blocks and inline code before script
// detection.
var (
	languageFenceRe  = regexp.MustCompile("(?s)```.*?(```|$)|~~~.*?(~~~|$)")
	languageInlineRe = regexp.MustCompile("`[^`\n]*`")
)

// RequestLanguage returns the upstream language tag of a web text request
// from the client's real user texts (Request.UserTexts, in order) and the
// client Accept-Language header.
func RequestLanguage(userTexts []string, acceptLanguage string) string {
	if n := len(userTexts); n > 0 {
		if tag := explicitLanguage(userTexts[n-1]); tag != "" {
			return tag
		}
	}
	for i := len(userTexts) - 1; i >= 0; i-- {
		tag, letters := scriptLanguage(userTexts[i])
		if letters < minLanguageLetters {
			continue
		}
		if tag != "" {
			return tag
		}
		break
	}
	if tag := topAcceptLanguage(acceptLanguage); tag != "" {
		return tag
	}
	return defaultRequestLanguage
}

// explicitLanguage returns the tag of the last explicit answer-language
// instruction in text ("" when there is none).
func explicitLanguage(text string) string {
	tag, at := "", -1
	for _, e := range explicitLanguageRes {
		locs := e.re.FindAllStringIndex(text, -1)
		if len(locs) == 0 {
			continue
		}
		if last := locs[len(locs)-1][0]; last > at {
			tag, at = e.tag, last
		}
	}
	return tag
}

// scriptLanguage returns the tag of the reliably identified script of text
// ("" for Latin or undetermined) and the number of letters outside code.
func scriptLanguage(text string) (string, int) {
	text = languageFenceRe.ReplaceAllString(text, " ")
	text = languageInlineRe.ReplaceAllString(text, " ")
	letters, han, kana, hangul := 0, 0, 0, 0
	for _, r := range text {
		switch {
		case unicode.In(r, unicode.Hiragana, unicode.Katakana):
			kana++
			letters++
		case unicode.Is(unicode.Hangul, r):
			hangul++
			letters++
		case unicode.Is(unicode.Han, r):
			han++
			letters++
		case unicode.IsLetter(r):
			letters++
		}
	}
	switch {
	case letters == 0:
		return "", 0
	case kana > 0:
		return "ja-JP", letters
	case hangul > 0:
		return "ko-KR", letters
	case han*10 >= letters*3:
		return "zh-CN", letters
	}
	return "", letters
}

// topAcceptLanguage returns the normalized tag with the highest q-weight of
// an Accept-Language header (the first one on ties; "" when none is valid).
func topAcceptLanguage(header string) string {
	type entry struct {
		tag   string
		q     float64
		order int
	}
	var entries []entry
	for i, part := range strings.Split(header, ",") {
		fields := strings.Split(part, ";")
		tag := normalizeLanguageTag(fields[0])
		if tag == "" {
			continue
		}
		q := 1.0
		for _, f := range fields[1:] {
			name, value, ok := strings.Cut(strings.TrimSpace(f), "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(name), "q") {
				continue
			}
			parsed, errParse := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if errParse != nil {
				parsed = 0
			}
			q = parsed
		}
		if q <= 0 {
			continue
		}
		entries = append(entries, entry{tag: tag, q: q, order: i})
	}
	if len(entries) == 0 {
		return ""
	}
	sort.SliceStable(entries, func(a, b int) bool { return entries[a].q > entries[b].q })
	return entries[0].tag
}

// normalizeLanguageTag validates a BCP 47 language tag of letters, digits
// and hyphens and normalizes its case (language lower, two-letter region
// upper, four-letter script title). It returns "" for "*" and invalid tags.
func normalizeLanguageTag(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 35 {
		return ""
	}
	subtags := strings.Split(raw, "-")
	for i, sub := range subtags {
		if sub == "" || len(sub) > 8 {
			return ""
		}
		for _, c := range sub {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
				return ""
			}
		}
		switch {
		case i == 0:
			if len(sub) < 2 || len(sub) > 3 {
				return ""
			}
			subtags[i] = strings.ToLower(sub)
		case len(sub) == 2:
			subtags[i] = strings.ToUpper(sub)
		case len(sub) == 4:
			subtags[i] = strings.ToUpper(sub[:1]) + strings.ToLower(sub[1:])
		default:
			subtags[i] = strings.ToLower(sub)
		}
	}
	return strings.Join(subtags, "-")
}
