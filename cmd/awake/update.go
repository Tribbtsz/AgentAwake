package main

// update.go — 检查有没有新版本
//
// 只做「检查 + 提示」，不下载、不替换。签名校验、增量包的替换流程属于
// 独立的下一步（需要发布私钥与 CI 配合），这里刻意不碰，避免半成品去动
// 正在运行的 exe。
//
// 数据来源是 GitHub Releases 的公开 API：
//   GET https://api.github.com/repos/<owner>/<repo>/releases/latest
// 未登录的调用每 IP 每小时 60 次，这里启动后查一次、之后 6 小时一次，
// 正常够用；但共享出口 IP 很容易被别人耗尽额度——限流时友好提示
// 重置时间并缓存到重置点，不重复打 API。
//
// 约定：
//   · 开发版（version == "dev"）不检查，本地构建不该被更新提示打扰。
//   · 网络失败一律安静忽略：离线、被墙、限流都不该在界面上刷错误。
//   · 用户点「跳过此版本」后，那个版本不再提示；更新版本照常提示。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// 仓库地址：与 README、release.yml 保持一致。
	updateRepo = "Tribbtsz/AgentAwake"

	// 检查节奏：启动后先等一下再查，之后每 6 小时一次。
	updateFirstDelay = 8 * time.Second
	updateInterval   = 6 * time.Hour
)

// updatePubKey 内置的更新公钥（Ed25519，base64 的 32 字节）。
// 公钥可以进仓库；对应私钥只存放在本机配置目录和 CI Secret 里，绝不入库。
// 发布时 CI 用私钥给 zip 的 SHA-256 签名，程序更新前验签，验不过不替换。
// 构建时可用 -ldflags "-X main.updatePubKey=..." 覆盖（测试用）。
var updatePubKey = "Au2G3Nk7tKxBqZxV5RKfGGAiIEfhQAOm3ZfyRNmUCI0="

// updateState 是一次检查的结果，只读地发给界面。
type updateState struct {
	Available bool   `json:"available"` // 有比当前新的版本
	Version   string `json:"version"`   // 最新版本号，如 v0.3.0
	Notes     string `json:"notes"`     // 更新说明（已经提炼过，不是 Release 原文）
	URL       string `json:"url"`       // 发布页地址
	CheckedAt string `json:"checkedAt"` // 上次检查时间（本地时间 HH:MM）
	Error     string `json:"error"`     // 只在手动检查时回填，后台检查留空
	Manual    bool   `json:"manual"`    // 这次结果是否来自用户手动点「检查」

	Installing   bool   `json:"installing"`   // 正在下载/校验/替换
	Progress     int    `json:"progress"`     // 0-100，下载阶段按字节算，其余阶段跳到 90+
	Stage        string `json:"stage"`        // 当前阶段文案
	InstallError string `json:"installError"` // 上次安装失败的原因
}

// updater 持有当前检查结果，供界面轮询读取。
//
// 只在自己的 goroutine 里写、轮询时读，用互斥体保护；不碰 mygo 的主线程。
type updater struct {
	mu    sync.Mutex
	state updateState

	// checking 防止两次检查叠加（启动一次 + 手动点一次）。
	checking bool
	// limitedUntil GitHub 未登录限额用完后的重置时间：在此之前不再打 API。
	limitedUntil time.Time
	// skipped 是用户点过「跳过」的版本号，来自 panel.json。
	skipped string

	// 安装进度（与检查结果分开存，snapshot 时合并）
	installing bool
	progress   int
	stage      string
	installErr string
}

var up = &updater{}

// updateCheck 发起一次检查。manual 为真时把错误写进结果，给用户看。
func (u *updater) check(manual bool) {
	u.mu.Lock()
	if u.checking {
		u.mu.Unlock()
		return
	}
	u.checking = true
	u.mu.Unlock()

	defer func() {
		u.mu.Lock()
		u.checking = false
		u.mu.Unlock()
	}()

	current := version
	st := updateState{}
	if current == "dev" {
		// 开发版：不联网，如实说明。
		st.CheckedAt = time.Now().Format("15:04")
		if manual {
			st.Error = "开发版不检查更新"
			st.Manual = true
		}
		u.set(st)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 限流窗口内：自动检查静默跳过，手动检查直接告知重置时间，不再打 API。
	u.mu.Lock()
	limitedUntil := u.limitedUntil
	u.mu.Unlock()
	if time.Now().Before(limitedUntil) {
		if manual {
			st.CheckedAt = time.Now().Format("15:04")
			st.Error = "GitHub 每小时限额已用完，" + limitedUntil.Format("15:04") + " 后再试"
			st.Manual = true
			u.set(st)
		}
		return
	}

	rel, err := fetchLatestRelease(ctx)
	if err != nil {
		st.CheckedAt = time.Now().Format("15:04")
		if manual {
			var rle *rateLimitError
			if errors.As(err, &rle) {
				st.Error = "GitHub 每小时限额已用完，" + rle.reset.Format("15:04") + " 后再试"
			} else {
				st.Error = "检查失败：" + err.Error()
			}
			st.Manual = true
		}
		u.set(st)
		return
	}

	st.CheckedAt = time.Now().Format("15:04")
	st.Manual = manual
	if cmpVersion(rel.TagName, current) > 0 && rel.TagName != u.skipped {
		st.Available = true
		st.Version = rel.TagName
		// 不把 Release 正文整段倒给用户：那里面混着下载/安装说明和提交流水，
		// 只留下能看懂的更新条目；提炼不出内容就用一句通用的。
		st.Notes = cleanReleaseNotes(rel.Body)
		if st.Notes == "" {
			st.Notes = "本次更新包含修复与改进。"
		}
		st.URL = rel.HTMLURL
	}
	u.set(st)
}

func (u *updater) set(st updateState) {
	u.mu.Lock()
	u.state = st
	u.mu.Unlock()
}

func (u *updater) snapshot() updateState {
	u.mu.Lock()
	defer u.mu.Unlock()
	st := u.state
	st.Installing = u.installing
	st.Progress = u.progress
	st.Stage = u.stage
	st.InstallError = u.installErr
	return st
}

// loop 是后台检查：启动后等一会儿，之后按固定间隔查一次。
// 面板退出时随进程结束，不需要单独的停止信号。
func (u *updater) loop() {
	time.Sleep(updateFirstDelay)
	for {
		u.check(false)
		time.Sleep(updateInterval)
	}
}

// ---------- GitHub Releases ----------

type ghAsset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
	Size int64  `json:"size"`
}

type ghRelease struct {
	TagName string    `json:"tag_name"`
	Name    string    `json:"name"`
	Body    string    `json:"body"`
	HTMLURL string    `json:"html_url"`
	Draft   bool      `json:"draft"`
	Assets  []ghAsset `json:"assets"`
}

// latestReleaseURL 更新源地址。环境变量可覆盖成内网地址，便于本地验证整条链路。
func latestReleaseURL() string {
	if v := strings.TrimSpace(os.Getenv("AGENTAWAKE_UPDATE_FEED")); v != "" {
		return v
	}
	return "https://api.github.com/repos/" + updateRepo + "/releases/latest"
}

// rateLimitError 未登录限额用完：reset 是额度重置时间。
type rateLimitError struct{ reset time.Time }

func (e *rateLimitError) Error() string {
	return "GitHub 接口限流（" + e.reset.Format("15:04") + " 重置）"
}

// rateLimitReset 判断响应头是不是「额度用完」，是则返回重置时间。
// 未登录每 IP 每小时 60 次，这个出口 IP 很容易被共享额度耗尽——
// 用完时 GitHub 返回 403 + X-RateLimit-Remaining: 0 + X-RateLimit-Reset。
func rateLimitReset(h http.Header) (time.Time, bool) {
	if h.Get("X-RateLimit-Remaining") != "0" && h.Get("Retry-After") == "" {
		return time.Time{}, false
	}
	if v := h.Get("X-RateLimit-Reset"); v != "" {
		if sec, err := strconv.ParseInt(v, 10, 64); err == nil && sec > 0 {
			return time.Unix(sec, 0), true
		}
	}
	if v := h.Get("Retry-After"); v != "" {
		if sec, err := strconv.Atoi(v); err == nil && sec >= 0 {
			return time.Now().Add(time.Duration(sec) * time.Second), true
		}
	}
	return time.Now().Add(time.Hour), true
}

func fetchLatestRelease(ctx context.Context) (*ghRelease, error) {
	url := latestReleaseURL()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	// GitHub 要求带 User-Agent；不用中文，避免存储层拒收。
	req.Header.Set("User-Agent", "AgentAwake-updater")
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		if reset, limited := rateLimitReset(resp.Header); limited {
			up.mu.Lock()
			up.limitedUntil = reset
			up.mu.Unlock()
			return nil, &rateLimitError{reset: reset}
		}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub 返回 %s", resp.Status)
	}
	var rel ghRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, err
	}
	if rel.Draft || rel.TagName == "" {
		return nil, fmt.Errorf("发布信息不完整")
	}
	return &rel, nil
}

// cleanReleaseNotes 把 Release 正文收成面板里能看懂的几条。
//
// Release 正文是给人去网页上看的：标题、下载、安装、校验命令全在里面，
// 还有一串提交流水（docs:/chore: 这类）。面板只需要「这版改了什么」，
// 所以只取「更新内容」一节，把约定式标题翻成大白话，开发类条目直接丢掉。
// 找不到这一节就只认条目行、最多 6 条；一条都剩不下返回空。
func cleanReleaseNotes(body string) string {
	typeWord := map[string]string{
		"feat": "新增", "fix": "修复", "perf": "优化", "refactor": "调整", "revert": "回退",
	}
	dropWord := map[string]bool{
		"docs": true, "chore": true, "ci": true, "test": true, "build": true, "style": true,
	}

	var out []string
	inSection := false
	seenSection := false
	for _, raw := range strings.Split(body, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "##") {
			// 只认「更新内容」这一节；进入别的节（下载/安装…）就停。
			if strings.Contains(line, "更新内容") {
				inSection = true
				seenSection = true
			} else if seenSection {
				break
			}
			continue
		}
		if seenSection && !inSection {
			continue
		}
		if !strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "*") {
			continue
		}
		text := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "-"), "*"))
		if text == "" {
			continue
		}
		// 约定式标题：feat(panel): xxx / fix: yyy
		word, rest, ok := splitConventional(text)
		if ok {
			if dropWord[word] {
				continue
			}
			if nice, keep := typeWord[word]; keep {
				text = nice + "：" + rest
			} else {
				text = rest
			}
		}
		if r := []rune(text); len(r) > 80 {
			text = string(r[:80]) + "…"
		}
		out = append(out, "- "+text)
		if len(out) >= 6 {
			break
		}
	}
	return strings.Join(out, "\n")
}

// splitConventional 拆 "feat(panel): xxx" → ("feat", "xxx", true)。
func splitConventional(s string) (string, string, bool) {
	i := strings.Index(s, ":")
	if i <= 0 || i > 24 {
		return "", s, false
	}
	head := s[:i]
	// head 只能是字母、数字和一对括号，网址（http://…）在这里不会命中。
	for _, r := range head {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '(' || r == ')' || r == '-' || r == '_') {
			return "", s, false
		}
	}
	if j := strings.Index(head, "("); j >= 0 {
		head = head[:j]
	}
	return strings.ToLower(head), strings.TrimSpace(s[i+1:]), true
}

// cmpVersion 比较两个版本号，返回 <0 / 0 / >0。
//
// 只解析 "v" 前缀 + 点分数字，够比较发布版本。解析不出来的段按 0 处理，
// 这样 v0.3 与 v0.3.0 视为相同，不会因为写法差异反复提示。
func cmpVersion(a, b string) int {
	pa := parseVersion(a)
	pb := parseVersion(b)
	for i := 0; i < 3; i++ {
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func parseVersion(s string) [3]int {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	// 预发布后缀（-beta.1）不参与比较：这里只关心是否「更新」。
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	var out [3]int
	for i, part := range strings.Split(s, ".") {
		if i >= 3 {
			break
		}
		n := 0
		for _, r := range part {
			if r < '0' || r > '9' {
				break
			}
			n = n*10 + int(r-'0')
		}
		out[i] = n
	}
	return out
}

// setSkipped 记住用户跳过的版本（写进 panel.json，跨启动保留）。
func (u *updater) setSkipped(v string) {
	u.mu.Lock()
	u.skipped = v
	if u.state.Available && u.state.Version == v {
		u.state = updateState{CheckedAt: u.state.CheckedAt}
	}
	u.mu.Unlock()
}

// loadSkipped 从配置里恢复「跳过此版本」。
func (u *updater) loadSkipped(v string) {
	u.mu.Lock()
	u.skipped = v
	u.mu.Unlock()
}

// 供 webapi 使用，避免直接暴露互斥体。
func updateSnapshot() updateState {
	if st, ok := debugUpdateState(); ok {
		return st
	}
	return up.snapshot()
}

// 调试辅助：环境变量里给一个假版本，本地看界面效果。
func debugUpdateState() (updateState, bool) {
	if os.Getenv("AGENTAWAKE_DEMO_UPDATE") == "" {
		return updateState{}, false
	}
	return updateState{
		Available: true,
		Version:   "v9.9.9",
		Notes:     "演示用更新说明：\n\n- 自动更新\n- 失败自动回滚",
		URL:       "https://github.com/" + updateRepo + "/releases",
		CheckedAt: time.Now().Format("15:04"),
	}, true
}
