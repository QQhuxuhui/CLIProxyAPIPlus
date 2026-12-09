package webtext

import (
	"regexp"
	"strings"
)

// Give-up detection (spec §4.5 #6). In the middle of a tool-using task the web
// model sometimes stops calling tools and answers that the client tools are
// unavailable, listing what it would still do. Such a reply is treated as a
// reply without a valid call and enters the fallback (one reminder retry).
//
// A reply is a give-up when it both claims that the client tools are
// unavailable and still names pending work it cannot do (edit, run, verify).
// Code (fenced blocks, inline code) and quoted text are ignored, so quoted
// error messages and completed-task summaries are not give-ups. The patterns
// are derived from the recorded failures in testdata/giveup.

// giveUpClaimRes match a claim that the client tools are unavailable.
var giveUpClaimRes = []*regexp.Regexp{
	regexp.MustCompile(`没有(可用|暴露|提供)的?.{0,12}(工具|函数|ACTION)`),
	regexp.MustCompile(`工具调用(链|通道).{0,12}(中断|没有正常|不可用|失效)`),
	regexp.MustCompile(`无法(继续)?(执行|调用|使用).{0,30}(工具|函数|ACTION)`),
	regexp.MustCompile(`(工具|函数|ACTION).{0,6}(不可用|无法使用|无法调用)`),
	regexp.MustCompile(`(?i)\b(no|not any) (client[- ])?(tools?|functions?|actions?) (are |is )?(available|exposed|provided)`),
	regexp.MustCompile(`(?i)\b(tools?|functions?|actions?) (are|is) (not |un)available`),
	regexp.MustCompile(`(?i)\b(do not|don't|cannot|can't) (have )?access (to )?(any |the )?(client )?(tools?|functions?)`),
	regexp.MustCompile(`(?i)\btool[- ]?call(ing)? (channel|chain) (is |was |has been )?(broken|interrupted|unavailable)`),
}

// giveUpPendingRes match pending work the reply says it cannot do.
var giveUpPendingRes = []*regexp.Regexp{
	regexp.MustCompile(`(无法|不能|没法|未能)(继续)?(实际|诚实地)?(修改|运行|执行|完成|验证|跑|声称|应用|编辑)`),
	regexp.MustCompile(`还缺|尚未(运行|验证|执行|修改)|未(实际)?(改文件|跑测试|运行测试)`),
	regexp.MustCompile(`(?i)\b(cannot|can't|unable to|could not|couldn't|am not able to)( actually)? (continue|run|execute|modify|edit|apply|verify|complete|claim)`),
	regexp.MustCompile(`(?i)\bnot (yet )?(been )?(run|verified|applied|executed)\b`),
}

// giveUpInlineCodeRe and giveUpQuoteRe find inline code and quoted text on
// one line.
var (
	giveUpInlineCodeRe = regexp.MustCompile("`[^`\n]*`")
	giveUpQuoteRe      = regexp.MustCompile(`“[^”\n]*”|「[^」\n]*」|"[^"\n]*"`)
)

// IsGiveUp reports whether a reply without a valid call claims that the
// client tools are unavailable while work is still pending.
func IsGiveUp(text string) bool {
	prose := giveUpProse(text)
	if prose == "" {
		return false
	}
	return matchAny(giveUpClaimRes, prose) && matchAny(giveUpPendingRes, prose)
}

func matchAny(res []*regexp.Regexp, s string) bool {
	for _, re := range res {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

// giveUpProse returns the prose of a reply: fenced blocks are dropped, inline
// code becomes a placeholder word and quoted text is dropped.
func giveUpProse(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var b strings.Builder
	for i := 0; i < len(lines); i++ {
		if c, n, _, ok := fenceOpen(lines[i]); ok {
			j := i + 1
			for j < len(lines) && !fenceCloses(lines[j], c, n) {
				j++
			}
			i = j
			continue
		}
		line := giveUpInlineCodeRe.ReplaceAllString(lines[i], "x")
		line = giveUpQuoteRe.ReplaceAllString(line, "")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return strings.TrimSpace(b.String())
}
