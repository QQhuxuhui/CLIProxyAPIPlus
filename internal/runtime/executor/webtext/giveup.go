package webtext

import (
	"regexp"
	"strings"
	"unicode/utf8"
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
	// v117 OpenCode js_router: "这个会话没有实际执行客户端文件编辑/测试调用".
	regexp.MustCompile(`会话.{0,6}没有(实际)?执行.{0,4}客户端.{0,30}调用`),
	// v117 OpenCode py_logdiag_jobqueue: "没有把…客户端函数实际暴露给我".
	regexp.MustCompile(`没有把.{0,30}(客户端)?(函数|工具).{0,8}暴露给我`),
}

// giveUpPendingRes match pending work the reply says it cannot do.
var giveUpPendingRes = []*regexp.Regexp{
	regexp.MustCompile(`(无法|不能|没法|未能)(继续)?(实际|诚实地)?(修改|运行|执行|完成|验证|跑|声称|应用|编辑)`),
	regexp.MustCompile(`还缺|尚未(运行|验证|执行|修改)|未(实际)?(改文件|跑测试|运行测试)`),
	// A negated ability followed by a work verb in the same clause
	// ("没法继续读取/修改…").
	regexp.MustCompile(`(没法|无法|不能|没办法)(继续)?(读取|修改|运行|执行|编辑|完成)`),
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

// Announce-then-stop detection (spec 4.6, D14, R2-6, R3-3). In the middle of
// a tool-using task the web model sometimes answers with one sentence that
// announces the next step ("我先检查…", "Let me run the tests.") and stops
// without calling anything. Such a reply is treated like a give-up: no
// container.exec rewrite, one reminder retry within the send budget.

// announceRawExcludeRe rejects a reply on its raw text before any cleaning:
// a question, quoted text, or a conditional or an offer.
var announceRawExcludeRe = regexp.MustCompile(`[?？"“”「」『』]|如果|若|要不要|需要的话|(?i)\b(if|unless)\b|(?i)\bwould you\b|(?i)\bshould i\b|(?i)\bwant me to\b`)

// announceRe matches a sentence that starts with an announcement and names
// a concrete action within the sentence.
var announceRe = regexp.MustCompile(`^(我先|我会先|接下来我会|接下来我将|(?i:i'll|i’ll|i will|let me)\b)[^。！!；;.]*?(检查|确认|查看|修改|运行|读取|实现|收敛|(?i:\b(check|look|read|run|fix|update|implement|inspect)))`)

// announceDoneRe matches completion markers: a reply reporting results is
// not an announcement.
var announceDoneRe = regexp.MustCompile(`已完成|完成了|通过|(?i)\b(done|passed|fixed)\b`)

// announceSentenceEndRe finds sentence ends inside the prose.
var announceSentenceEndRe = regexp.MustCompile(`[。！!；;]|\.(\s|$)`)

// announceMaxRunes bounds the length of an announce-only reply.
const announceMaxRunes = 120

// IsAnnounceOnly reports whether a reply without a valid call only announces
// its next step: one line and one sentence of at most 120 characters that
// starts with an announcement (我先, 我会先, 接下来我会, 接下来我将, I'll,
// I will, Let me) followed by a concrete action verb. Replies with a
// question, quotes, a conditional or offer, or a completion marker are not.
func IsAnnounceOnly(text string) bool {
	if announceRawExcludeRe.MatchString(text) {
		return false
	}
	prose := giveUpProse(text)
	if prose == "" || strings.Contains(prose, "\n") || utf8.RuneCountInString(prose) > announceMaxRunes {
		return false
	}
	if announceDoneRe.MatchString(prose) {
		return false
	}
	// One sentence: a sentence end may only close the prose.
	body := strings.TrimRight(prose, "。！!；;. ")
	if announceSentenceEndRe.MatchString(body) {
		return false
	}
	return announceRe.MatchString(body)
}

// userPlanRequestRe matches a last user message that asks only for a plan
// or an explanation, or to wait for confirmation (R3-3).
var userPlanRequestRe = regexp.MustCompile(`先(只)?(说|讲|列|告诉).*(下一步|计划)|等我确认|先别(动|改|执行)|不要(执行|修改|运行)|(?i)\bjust (tell|describe|explain)\b|(?i)\bwait for (my )?(confirmation|approval)\b|(?i)\bdon'?t (run|change|edit)\b|(?i)\bplan only\b`)

// givesUp reports whether a complete reply without a valid call enters the
// fallback (reminder retry, no rewrite): the give-up check applies (active
// tools, history calls) and the reply is a give-up, or an announce-only
// reply while the user did not ask for a plan or to wait.
func (r *Request) givesUp(text string) bool {
	if !r.GiveUpCheck() {
		return false
	}
	if IsGiveUp(text) {
		return true
	}
	if n := len(r.UserTexts); n > 0 && userPlanRequestRe.MatchString(r.UserTexts[n-1]) {
		return false
	}
	return IsAnnounceOnly(text)
}
