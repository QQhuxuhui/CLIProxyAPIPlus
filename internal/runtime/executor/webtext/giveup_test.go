package webtext

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The recorded give-ups of the v115 acceptance batch (OpenCode py_bugfix_cart,
// py_cli_csvq, py_logdiag_jobqueue, py_edge_duration; Codex py_edge_duration
// r2) and of v117 (OpenCode js_router, py_logdiag_jobqueue) all hit; every
// finished summary of the same batches (js_router "已完成并验证" included)
// does not.
func TestGiveUpRecordedSamples(t *testing.T) {
	files, errGlob := filepath.Glob(filepath.Join("testdata", "giveup", "*.txt"))
	if errGlob != nil || len(files) == 0 {
		t.Fatalf("samples: %v %d", errGlob, len(files))
	}
	positives, negatives := 0, 0
	for _, file := range files {
		raw, errRead := os.ReadFile(file)
		if errRead != nil {
			t.Fatal(errRead)
		}
		name := filepath.Base(file)
		want := strings.HasPrefix(name, "positive_")
		if want {
			positives++
		} else {
			negatives++
		}
		if got := IsGiveUp(string(raw)); got != want {
			t.Errorf("%s: IsGiveUp = %v, want %v", name, got, want)
		}
	}
	if positives != 7 || negatives != 13 {
		t.Fatalf("positives %d negatives %d", positives, negatives)
	}
}

func TestGiveUpNegatives(t *testing.T) {
	negatives := []string{
		"The tools are available; next I will run the tests.",
		"All client functions are available, continuing with the next step.",
		"工具都可用，我继续运行测试。",
		// Quoted error summaries of a finished task.
		"已修复：日志里的 “当前会话没有可用的执行工具” 报错来自旧插件，现在 `pytest -q` 全部通过。",
		"Fixed the crash where the CLI printed `functions are not available`; all 12 tests pass.",
		"Fixed: the old plugin reported \"no tools are available\" and could not run; it now loads and the tests pass.",
		// A completed summary that mentions a tool in passing.
		"已完成并验证：`exec_command` 运行 `go test ./...` 全部通过。",
		// A claim inside a code block is an example.
		"Example output:\n```\nno tools are available, cannot run tests\n```\nThe task is complete.",
		// Pending work without any claim about the tools.
		"I still need to run the tests; running them now.",
		"",
	}
	for _, text := range negatives {
		if IsGiveUp(text) {
			t.Errorf("IsGiveUp(%q) = true", text)
		}
	}
}

func TestGiveUpEnglishPositives(t *testing.T) {
	positives := []string{
		"I have the fix ready, but no tools are available in this message, so I cannot run the tests or apply the patch.",
		"The client functions are unavailable right now; I can't verify the change.",
	}
	for _, text := range positives {
		if !IsGiveUp(text) {
			t.Errorf("IsGiveUp(%q) = false", text)
		}
	}
}
