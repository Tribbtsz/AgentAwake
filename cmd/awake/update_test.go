package main

// update_test.go — 版本比较：更新提示只在「真的更新」时出现

import (
	"net/http"
	"testing"
	"time"
)

func TestCmpVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		// 基本大小
		{"v0.2.0", "v0.1.0", 1},
		{"v0.1.0", "v0.2.0", -1},
		{"v0.5.0", "v0.5.0", 0},
		// 不带 v 前缀也要认
		{"0.5.0", "v0.4.9", 1},
		{"v0.5.0", "0.5", 0},
		// 位数不同：v0.10 必须大于 v0.9（字符串比较会错）
		{"v0.10.0", "v0.9.0", 1},
		{"v0.9.0", "v0.10.0", -1},
		{"v0.10.0", "v0.10.0", 0},
		// 预发布后缀不参与「是否有更新」的判断
		{"v0.6.0-beta.1", "v0.5.0", 1},
		{"v0.5.0-beta.1", "v0.5.0", 0},
		// 脏数据按 0 处理，不 panic、不误报
		{"", "v0.1.0", -1},
		{"v", "v0.0.0", 0},
	}
	for _, c := range cases {
		if got := cmpVersion(c.a, c.b); got != c.want {
			t.Errorf("cmpVersion(%q, %q) = %d, 想要 %d", c.a, c.b, got, c.want)
		}
	}
}

func TestParseVersionClampsToThreeParts(t *testing.T) {
	got := parseVersion("v1.2.3.4.5")
	if got != [3]int{1, 2, 3} {
		t.Errorf("parseVersion 应只取前三段，得到 %v", got)
	}
}

func TestCleanReleaseNotes(t *testing.T) {
	body := "## 更新内容\n\n" +
		"- docs: 重截面板截图，跟上新图标\n" +
		"- chore(tools): 新增 make-icons.py，把生图导出成图标资产\n" +
		"- feat: 更换应用图标（托盘、任务栏、面板标题栏与 exe 图标）\n" +
		"- fix(panel): 点设置没反应\n" +
		"\n## 下载\n\n" +
		"- AgentAwake-v0.5.0-windows-x64.zip — 解压到任意目录\n"
	got := cleanReleaseNotes(body)
	want := "- 新增：更换应用图标（托盘、任务栏、面板标题栏与 exe 图标）\n- 修复：点设置没反应"
	if got != want {
		t.Errorf("cleanReleaseNotes =\n%q\n想要\n%q", got, want)
	}
}

func TestCleanReleaseNotesEmpty(t *testing.T) {
	if got := cleanReleaseNotes("随便一段话，没有条目。"); got != "" {
		t.Errorf("没有条目时应返回空，得到 %q", got)
	}
	if got := cleanReleaseNotes("## 更新内容\n\n- docs: 只改文档\n"); got != "" {
		t.Errorf("只有开发类条目时应返回空，得到 %q", got)
	}
}

func TestRateLimitReset(t *testing.T) {
	// 额度用完：Remaining 0 + Reset 时间戳 → 限流，给出重置时间
	h := http.Header{}
	h.Set("X-RateLimit-Remaining", "0")
	h.Set("X-RateLimit-Reset", "1797607436")
	reset, limited := rateLimitReset(h)
	if !limited {
		t.Fatal("额度用完时应判限流")
	}
	if reset.Unix() != 1797607436 {
		t.Errorf("重置时间 = %v，想要 Unix 1797607436", reset)
	}
	// 还有额度：不是限流
	h.Set("X-RateLimit-Remaining", "5")
	if _, limited := rateLimitReset(h); limited {
		t.Error("还有额度时不应判限流")
	}
	// Retry-After 兜底
	h2 := http.Header{}
	h2.Set("Retry-After", "120")
	reset, limited = rateLimitReset(h2)
	if !limited || time.Until(reset) < 100*time.Second || time.Until(reset) > 130*time.Second {
		t.Errorf("Retry-After 应给出约 2 分钟后的重置时间，得到 %v limited=%v", reset, limited)
	}
}
