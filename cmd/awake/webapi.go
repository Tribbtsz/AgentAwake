package main

// webapi.go — 面板的 Go 侧：内嵌前端 + 暴露给 JS 的接口
//
// 界面是 HTML/CSS（web/），通过 window.mygo.call("Api.Xxx") 调用这里。
// 托盘、任务栏任务胶囊、状态轮询仍然是原生 Go。
//
// 线程模型：绑定方法由 mygo 放在各自的 goroutine 上执行，而 app 状态
// （snap/cfg/page/win/bar）只在主线程读写。所有会碰这些状态的入口都经过
// onUI 回到主线程，避免数据竞争和偶发的界面错乱。

import (
	"embed"
	"fmt"
	"io/fs"
	"os/exec"
	"strings"
	"time"

	"github.com/egoist/mygo"
)

//go:embed all:web
var webFS embed.FS

func initFrontend() {
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		return
	}
	mygo.SetFrontend(sub)
}

// onUI 在 UI 线程上执行并取回结果。已经在主线程时直接执行。
// 测试或启动早期还没有 UI 循环，此时直接执行，避免死等。
func onUI[T any](fn func() T) T {
	if !mygo.App.IsReady() {
		return fn()
	}
	var v T
	mygo.RunOnMain(func() { v = fn() })
	return v
}

// ---------- 给前端的 DTO ----------

type leaseDTO struct {
	ID     string `json:"id"`
	Key    string `json:"key"`
	Name   string `json:"name"`
	Mode   string `json:"mode"`
	Active bool   `json:"active"`
	Detail string `json:"detail"`
	Until  string `json:"until"` // deadline 租约的到期时间（RFC3339），release 模式为空
}

type stateDTO struct {
	Holding      bool       `json:"holding"`
	Error        string     `json:"error"`
	Label        string     `json:"label"`
	Sub          string     `json:"sub"`
	Sleep        string     `json:"sleep"`
	Hibernate    string     `json:"hibernate"`
	Display      string     `json:"display"`
	Leases       []leaseDTO `json:"leases"`
	OffsetX      int        `json:"offsetX"`
	ShowBar      bool       `json:"showBar"`
	MaxHours     int        `json:"maxHours"`
	Pulse        bool       `json:"pulse"`
	Theme        string     `json:"theme"` // dark（默认）/ light
	WantSettings bool       `json:"wantSettings"`
	Build        string     `json:"build"`
	Update       updateDTO  `json:"update"`
	AutoCheck    bool       `json:"autoCheckUpdate"`
}

// Api 暴露给界面
type Api struct{ a *app }

// updateDTO 是 updateState 发到前端的形态（字段名与 app.js 对齐）。
type updateDTO struct {
	Available bool   `json:"available"`
	Version   string `json:"version"`
	Notes     string `json:"notes"`
	URL       string `json:"url"`
	CheckedAt string `json:"checkedAt"`
	Error     string `json:"error"`
	Manual    bool   `json:"manual"`

	Installing   bool   `json:"installing"`
	Progress     int    `json:"progress"`
	Stage        string `json:"stage"`
	InstallError string `json:"installError"`
}

func toUpdateDTO(s updateState) updateDTO {
	return updateDTO{
		Available:    s.Available,
		Version:      s.Version,
		Notes:        s.Notes,
		URL:          s.URL,
		CheckedAt:    s.CheckedAt,
		Error:        s.Error,
		Manual:       s.Manual,
		Installing:   s.Installing,
		Progress:     s.Progress,
		Stage:        s.Stage,
		InstallError: s.InstallError,
	}
}

func (api Api) State() stateDTO {
	if api.a == nil {
		return stateDTO{Leases: []leaseDTO{}}
	}
	return onUI(func() stateDTO {
		a := api.a
		s := a.snap
		dto := stateDTO{
			Holding:      s.Holding,
			Error:        s.Err,
			Sleep:        secs(s.Power.SleepAC),
			Hibernate:    secs(s.Power.HibAC),
			Display:      secs(s.Power.DisplayAC),
			OffsetX:      a.cfg.OffsetX,
			ShowBar:      a.cfg.ShowBar,
			MaxHours:     a.cfg.MaxHours,
			Pulse:        a.cfg.Pulse,
			Theme:        normalizeTheme(a.cfg.Theme),
			WantSettings: a.pendingSettings,
			Build:        buildStamp(),
			AutoCheck:    a.cfg.AutoCheckUpdate,
			Update:       toUpdateDTO(updateSnapshot()),
			Leases:       make([]leaseDTO, 0, len(s.Leases)),
		}
		a.pendingSettings = false
		if dto.MaxHours <= 0 {
			dto.MaxHours = 12
		}

		switch {
		case s.Err != "" && !s.Holding:
			dto.Label = "出错"
			dto.Sub = s.Err
		case s.Holding:
			dto.Label = "保持中"
			dto.Sub = fmt.Sprintf("%d 个租约生效 · 守护进程 %s", activeCount(s.Leases), pidText(s.SupervisorPID))
		default:
			dto.Label = "空闲"
			dto.Sub = "没有租约，按系统原设置睡眠"
		}

		for _, l := range s.Leases {
			dto.Leases = append(dto.Leases, leaseDTO{
				ID:     l.ID,
				Key:    l.Key,
				Name:   l.Name,
				Mode:   l.Mode,
				Active: l.Active,
				Detail: leaseDetailText(l),
				Until:  l.Deadline,
			})
		}
		return dto
	})
}

// InitialPage 启动时显示哪一页（--settings 直接进设置）。
// 只生效一次：之后从托盘打开面板都回到状态页。
func (api Api) InitialPage() string {
	if api.a == nil {
		return "status"
	}
	return onUI(func() string {
		page := api.a.startPage
		api.a.startPage = ""
		if page == "" {
			return "status"
		}
		return page
	})
}

// BarState 任务栏小条的状态
type barStateDTO struct {
	State   string `json:"state"` // idle | on | err
	Label   string `json:"label"`
	Count   string `json:"count"`
	Holding bool   `json:"holding"`
	Pulse   bool   `json:"pulse"`
}

func (api Api) BarState() barStateDTO {
	if api.a == nil {
		return barStateDTO{State: "idle", Label: "空闲", Count: "租约 0"}
	}
	return onUI(func() barStateDTO {
		a := api.a
		state := "idle"
		if a.snap.Err != "" && !a.snap.Holding {
			state = "err"
		} else if a.snap.Holding {
			state = "on"
		}
		return barStateDTO{
			State:   state,
			Label:   a.statusLabel(),
			Count:   leaseCountText(activeCount(a.snap.Leases)),
			Holding: a.snap.Holding,
			Pulse:   a.cfg.Pulse,
		}
	})
}

// BarDebug 调试输出（旧版小条页面用它回报状态；原生胶囊不再需要，保留无害）
func (api Api) BarDebug(msg string) bool {
	dbg("%s", "bar: "+msg)
	return true
}

// InitialToast 仅在设置环境变量时返回演示文案，用于视觉验收
func (api Api) InitialToast() string {
	if api.a == nil {
		return ""
	}
	return onUI(func() string { return api.a.debugToast })
}

// defaultAgentPromptTemplate 标题栏「复制提示词」的默认内容（纯英文，给 agent 读）。
// %d 是 agent 租约的兜底上限（小时）。
const defaultAgentPromptTemplate = `AgentAwake keeps this Windows PC awake while you work. It only prevents sleep and hibernation; the display still turns off normally.

Declare a lease before long-running work:

    awake acquire -name "<short-task-name>" -followpid <YOUR_PID> -json

The JSON result contains "id" (the full lease id) and "key" (a short key for this lease). Keep the key with your task.

When the work ends, release only your own lease, in both success and failure paths:

    awake release -key <KEY>

You can also release by the full id:

    awake release -id <ID>

Never use "awake release -all" or "awake release -name ...": they can release other agents' leases. Do not edit or delete lease files by hand.

A lease also ends automatically when the bound process exits, or when the maximum lifetime expires (currently %d hours; adjustable in AgentAwake settings). Check state with:

    awake status -json

awake.exe ships next to the AgentAwake panel; add its folder to PATH or call it by its full path.
`

// defaultAgentPrompt 按当前设置生成默认提示词
func defaultAgentPrompt(maxHours int) string {
	if maxHours <= 0 {
		maxHours = 12
	}
	return fmt.Sprintf(defaultAgentPromptTemplate, maxHours)
}

// Prompt 返回当前提示词：用户改过就用用户的，否则用内置默认
func (api Api) Prompt() string {
	if api.a == nil {
		return defaultAgentPrompt(12)
	}
	return onUI(func() string {
		if p := strings.TrimSpace(api.a.cfg.AgentPrompt); p != "" {
			return p
		}
		return defaultAgentPrompt(api.a.cfg.MaxHours)
	})
}

// SetPrompt 保存用户编辑过的提示词（空字符串表示恢复默认）
func (api Api) SetPrompt(text string) bool {
	if api.a == nil {
		return false
	}
	text = strings.TrimSpace(text)
	return onUI(func() bool {
		api.a.cfg.AgentPrompt = text
		savePanelConfig(api.a.cfg)
		return true
	})
}

// DefaultPrompt 返回内置默认提示词（只读取，不修改已保存内容）
func (api Api) DefaultPrompt() string {
	if api.a == nil {
		return defaultAgentPrompt(12)
	}
	return onUI(func() string { return defaultAgentPrompt(api.a.cfg.MaxHours) })
}

// CopyText 写入系统剪贴板（WebView 里 navigator.clipboard 不一定可用）
func (api Api) CopyText(text string) bool {
	if text == "" {
		return false
	}
	return onUI(func() bool {
		mygo.Clipboard.WriteText(text)
		return true
	})
}

const (
	panelWidth     = 420
	panelMinHeight = 240
	// 首页和设置页共用的最大高度（DIP）：取原来首页上限 544 与设置页上限 800 的中间值。
	// 首页随租约增多最多长到这里，设置页也最多长到这里，再长就整页滚动。
	panelMaxHeight = 672
	// settingsHeight 是设置页的首帧高度；页面量好真实内容高度后会调用
	// FitHeight 修正，避免窗口打开瞬间底部被裁掉。
	settingsHeight = 512
	// logFixedHeight 日志页固定高度：列表内部滚动，窗口不随内容伸缩
	logFixedHeight = 480
)

// SetPage 切换页面时同步调整窗口高度（状态页按租约数，历史/设置页按内容）
func (api Api) SetPage(name string) bool {
	if api.a == nil {
		return false
	}
	return onUI(func() bool {
		if api.a.win == nil {
			return false
		}
		switch name {
		case "settings":
			api.a.page = pageSettings
			h := api.a.settingsH
			if h <= 0 {
				h = settingsHeight
			}
			api.a.win.SetSize(panelWidth, h)
		case "log":
			api.a.page = pageLog
			api.a.win.SetSize(panelWidth, logFixedHeight)
		default:
			api.a.page = pageStatus
			api.a.win.SetSize(panelWidth, api.a.statusHeight())
		}
		return true
	})
}

// FitHeight 由页面测量内容高度后调用：窗口贴合内容，底部不再被裁掉。
// 状态页和设置页都适用（日志页固定高度）；高度上限取面板所在显示器的
// 工作区（面板可能在副屏），避免页面量出异常值时窗口失控。
func (api Api) FitHeight(h int) bool {
	if api.a == nil {
		return false
	}
	return onUI(func() bool {
		if api.a.win == nil {
			return false
		}
		maxH := panelMaxHeight
		if wa := windowWorkHeightDip(api.a.win.NativeHandle()); wa > 0 && wa-8 < maxH {
			maxH = wa - 8
		}
		h = clampInt(h, panelMinHeight, maxH)
		changed := true
		switch api.a.page {
		case pageSettings:
			changed = api.a.settingsH != h
			api.a.settingsH = h
		case pageStatus:
			changed = api.a.statusH != h
			api.a.statusH = h
			api.a.statusMeasured = true
		default:
			return false
		}
		if api.a.panelDragging {
			return true // 拖动中只记高度，不动窗口
		}
		if changed {
			api.a.win.SetSize(panelWidth, h)
		}
		if api.a.winPending {
			// 首帧量高到了：以最终尺寸显示，不再先按公式高度闪一下回弹
			api.a.showPanelWindow()
		}
		return true
	})
}

// statusHeight 状态页高度：优先用页面实测的自然高度（FitHeight 回传，
// 随租约增减、更新卡片展开收起、报错条出现而实时变化），还没量到时
// 用公式兜底：固定区 + 租约行数，与设置页共用 panelMaxHeight。
// 公式只在窗口创建和页面首次量高之前用，不再是常态的高度来源——
// 以前靠它预设高度并预占行，内容真正变高/变矮时窗口必然慢半拍或跳动。
func (a *app) statusHeight() int {
	if a.statusH > 0 {
		return clampInt(a.statusH, panelMinHeight, panelMaxHeight)
	}
	h := 352 + len(a.snap.Leases)*64
	if a.updateOpen {
		h += 172 // 更新卡片占的高度，不加的话会把手动定时那一行挤出窗口
	}
	if h > panelMaxHeight {
		h = panelMaxHeight
	}
	return h
}

// fitPanel 状态变化后按内容调整窗口高度。
// 只对状态页生效：日志/设置页有各自的固定或量高高度，不能被轮询拽回去。
// 目标高度和现在一样就不调 SetSize：倒计时之类的详情变化不该让窗口
// 反复重设尺寸（DPI 跨屏刷新走 fitPanelMode(true) 强制一次）。
func (a *app) fitPanel() { a.fitPanelMode(false) }

func (a *app) fitPanelMode(force bool) {
	if a.win == nil || a.page != pageStatus || a.panelDragging {
		return
	}
	if !force && a.statusMeasured {
		return // 已实测驱动：Go 不按公式设高，只等页面经 FitHeight 一步调到位
	}
	h := a.statusHeight()
	if !force {
		if w, hh := a.win.Size(); w == panelWidth && hh == h {
			return
		}
	}
	a.win.SetSize(panelWidth, h)
}

// ---------- 动作（同步执行，错误回传给页面） ----------

func (api Api) HoldMinutes(m int) error {
	if m <= 0 {
		m = 30
	}
	return api.hold("hold", "-For", fmt.Sprintf("%dm", m), "-Name", "manual")
}

func (api Api) HoldUntil(hhmm string) error {
	if hhmm == "" {
		hhmm = "06:00"
	}
	return api.hold("hold", "-Until", hhmm, "-Name", "manual")
}

func (api Api) Release(id string) error {
	return api.run("release", "-Id", id)
}

func (api Api) Stop() error {
	return api.run("stop")
}

// hold 执行手动保持类动作（申请租约）。
// 窗口高度跟着页面走（实测高度），这里不再预先把窗口撑高。
func (api Api) hold(args ...string) error {
	out, err := runCLI(args...)
	logAction(args, err, out)
	return api.finish(out, err)
}

// run 执行一次 CLI 动作（释放/停止）。
func (api Api) run(args ...string) error {
	out, err := runCLI(args...)
	logAction(args, err, out)
	return api.finish(out, err)
}

// finish 刷新快照，并把失败时 CLI 的输出交给页面显示。
// 租约数变了就作废页面实测的旧高度；高度调整由页面在渲染新行后经
// FitHeight 一步完成（Go 侧 fitPanel 在实测驱动后不再按公式插手，
// 避免「公式撑一下、实测拉回去」的两段式跳动）。80ms 后的 fitPanel
// 只是页面始终没量高时的兜底。
func (api Api) finish(out string, err error) error {
	snap := readSnapshot()
	api.a.update(func() {
		// 只有租约数变了才作废实测高度（结构变化）；详情文本的变
		// 化（倒计时）不值得让窗口在公式/实测之间跳一回。
		if len(snap.Leases) != len(api.a.snap.Leases) {
			api.a.statusH = 0
		}
		api.a.snap = snap
	})
	time.AfterFunc(80*time.Millisecond, func() {
		api.a.update(api.a.fitPanel)
	})
	if err == nil {
		return nil
	}
	if msg := strings.TrimSpace(out); msg != "" {
		return fmt.Errorf("%s", msg)
	}
	return err
}

// ---------- 更新 ----------

// CheckUpdate 手动检查一次。结果是异步的：界面轮询 State 取回。
// 返回 true 表示这次请求已被受理（重复点击会被忽略）。
func (api Api) CheckUpdate() bool {
	go up.check(true)
	return true
}

// SkipUpdate 跳过指定版本：不再提示，直到出现更新版本。
func (api Api) SkipUpdate(ver string) bool {
	if ver == "" {
		return false
	}
	return onUI(func() bool {
		api.a.cfg.SkippedUpdate = ver
		savePanelConfig(api.a.cfg)
		up.setSkipped(ver)
		return true
	})
}

// SetAutoCheckUpdate 开关自动检查更新。
func (api Api) SetAutoCheckUpdate(v bool) bool {
	return onUI(func() bool {
		api.a.cfg.AutoCheckUpdate = v
		savePanelConfig(api.a.cfg)
		return true
	})
}

// InstallUpdate 点「立即更新」后在后台下载并替换。进度由轮询 State 带回。
// 替换成功后脚本会拉起新版，本进程随后退出，不需要前端再做什么。
func (api Api) InstallUpdate() bool {
	if up.snapshot().Installing {
		return false
	}
	go func() {
		_ = installUpdate(api.a, false)
	}()
	return true
}

// OpenReleasePage 在默认浏览器里打开发布页（用户选择自己下载时用）。
func (api Api) OpenReleasePage(url string) bool {
	if url == "" {
		url = "https://github.com/" + updateRepo + "/releases/latest"
	}
	// 只允许 http(s)：这个参数来自网络，不能让它变成任意命令。
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
		return false
	}
	if err := exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", url).Start(); err != nil {
		dbg("打开发布页失败: %v", err)
		return false
	}
	return true
}

// SetUpdateOpen 更新卡片展开/收起时同步窗口高度（状态页）。
func (api Api) SetUpdateOpen(open bool) bool {
	if api.a == nil {
		return false
	}
	return onUI(func() bool {
		if api.a.updateOpen == open {
			return true
		}
		api.a.updateOpen = open
		api.a.fitPanel()
		return true
	})
}

func (api Api) SetOffset(px int) bool {
	return onUI(func() bool {
		api.a.cfg.OffsetX = clampInt(px, -1400, 1400)
		savePanelConfig(api.a.cfg)
		api.a.applyPosition()
		return true
	})
}

func (api Api) SetShowBar(v bool) bool {
	return onUI(func() bool {
		api.a.cfg.ShowBar = v
		savePanelConfig(api.a.cfg)
		api.a.applyBarVisibility()
		return true
	})
}

func (api Api) SetPulse(v bool) bool {
	return onUI(func() bool {
		api.a.cfg.Pulse = v
		savePanelConfig(api.a.cfg)
		// 呼吸是由绘制帧驱动的：立刻重绘一次，让胶囊马上切到静态绿/开始呼吸
		api.a.invalidate()
		return true
	})
}

// PanelDrag 标题栏拖动的开始/结束通知（页面按下标题栏时调用）。
// 拖动本身在 Go 里按物理像素轮询光标完成（dragLoop）：页面坐标是 DIP，
// 两台屏 DIP 锚点不同、跨屏时 screenX 有跳变，拿它算位置会来回拽窗口。
// 开始：暂停 fitPanel/DPI 适配并起拖动循环；
// 结束：停循环、存真实物理位置、套用拖动期间记下的高度。
func (api Api) PanelDrag(begin bool) bool {
	if api.a == nil {
		return false
	}
	return onUI(func() bool {
		if begin {
			api.a.beginPanelDrag()
			return true
		}
		api.a.endPanelDrag()
		return true
	})
}

func (api Api) SetTheme(theme string) bool {
	return onUI(func() bool {
		api.a.cfg.Theme = normalizeTheme(theme)
		savePanelConfig(api.a.cfg)
		return true
	})
}

func (api Api) SetMaxHours(h int) bool {
	return onUI(func() bool {
		api.a.cfg.MaxHours = clampInt(h, 1, 24)
		savePanelConfig(api.a.cfg)
		return true
	})
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// ---------- 供界面/原生共用的辅助 ----------

func pidText(pid int) string {
	if pid == 0 {
		return "未运行"
	}
	return fmt.Sprintf("PID %d", pid)
}

func leaseDetailText(l leaseView) string {
	parts := ""
	if l.Key != "" {
		parts = "密钥 " + l.Key
	}
	if l.Mode == "deadline" && l.Active {
		if parts != "" {
			parts += " · "
		}
		return parts + "剩 " + spanText(l.Remaining)
	}
	if l.Mode == "release" {
		if l.PID != 0 {
			if parts != "" {
				parts += " · "
			}
			parts += fmt.Sprintf("进程 %d（%s）", l.PID, l.ProcessName)
		}
		if l.MaxUntil != "" {
			if tm, err := time.Parse(time.RFC3339Nano, l.MaxUntil); err == nil {
				if parts != "" {
					parts += " · "
				}
				parts += "最长到 " + tm.Format("01-02 15:04")
			}
		}
	}
	return parts
}

// applyPosition 把位置改动立刻反映到任务胶囊（主线程调用）
func (a *app) applyPosition() {
	if a.bar == nil {
		return
	}
	switch {
	case a.embedded:
		a.positionInTaskbar()
	case a.overTaskbar:
		a.positionOverTaskbar()
	default:
		a.placeTrafficBar()
	}
}

// applyBarVisibility 显示/隐藏任务胶囊（主线程调用）
func (a *app) applyBarVisibility() {
	if a.bar == nil {
		return
	}
	if a.cfg.ShowBar {
		a.barSuppressed = false
		a.applyPosition()
		a.showBar()
	} else {
		a.bar.Hide()
	}
}
