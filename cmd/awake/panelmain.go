package main

// panelmain.go — 托盘模式：从原来的 panel\main.go 合并进来
//
// 原来 panel.exe 是独立的 GUI 程序，靠拉起 awake.exe 子进程执行动作；
// 合并成一个 exe 之后，托盘就是同一个进程的「无子命令」模式：
//   · 先 detachConsole()，双击时控制台黑窗立刻消失
//   · 单实例锁与原来一致（同一个 AgentAwake 名）
//   · 动作直接调用 dispatch()，不再创建子进程

import (
	"fmt"
	"os"
	"strings"
	"time"
	"unsafe"

	"github.com/egoist/mygo"
)

// ---------- 应用 ----------

type app struct {
	snap snapshot
	cfg  panelConfig

	win  *mygo.Window
	tray *mygo.Tray
	bar  *mygo.Window

	// 胶囊（原生 ui）：状态、窗口底色（嵌入模式才用）、模式文案
	barUI    barUI
	barBG    string
	barMode  string
	quitting bool

	embedded        bool      // 任务胶囊是否已嵌进任务栏（SetParent）
	overTaskbar     bool      // 覆盖模式：顶层窗口压在任务栏空白区
	barSuppressed   bool      // 任务栏被隐藏/全屏时临时收起胶囊
	barHideStreak   int       // 「该收起」连续出现的次数（防抖：开机重建任务栏的抖动不应反复显隐）
	statusH         int       // 状态页实测高度（JS 量好后回传，0 = 还没量到，用公式兜底）
	statusMeasured  bool      // 页面已实测过高度：此后窗口高度只由 FitHeight 驱动，Go 不再按公式插手（避免两段式跳动）
	panelDPI        uint32    // 面板窗口上次所在显示器的 DPI（变了就重设尺寸，刷新 WebView 缩放）
	barW            int       // 任务栏胶囊宽度（跟随内容）
	page            panelPage // 当前页：状态 / 历史 / 设置
	panelDragging   bool      // 面板标题栏正在被拖动（暂停 fitPanel/DPI 适配，避免抢窗口位置）
	winPending      bool      // 面板已创建但还没显示（等首帧量高，避免按公式高度闪一下再回弹）
	settingsH       int       // 设置页量出的内容高度（0 表示还没量过，用公式兜底）
	startPage       string    // 启动时打开的页面
	debugToast      string    // 视觉验收用：启动时弹一条 toast
	pendingSettings bool      // 已请求切到设置页，前端轮询时消费
	shownAt         time.Time // 面板打开时刻，用于过滤开窗瞬间的误触
	updateOpen      bool      // 更新卡片是否展开（展开时状态页要长高）
	animGen         uint64    // 高度动画代次；每启动或取消一次自增，过期帧直接丢弃
	animActive      bool      // 高度动画正在跑
	animTarget      int       // 本次高度动画的目标（DIP）
	animApplied     int       // 最近一次已请求的高度，用于去重（DIP）
}

type panelPage int

const (
	pageStatus panelPage = iota
	pageLog
	pageSettings
)

// panelBackground 窗口底色，与 style.css 的 --bg 保持一致
func panelBackground(theme string) string {
	if normalizeTheme(theme) == "light" {
		return "#f2f3f5"
	}
	return "#17191d"
}

func (a *app) invalidate() {
	if a.bar != nil {
		a.bar.Invalidate()
	}
	if a.win != nil {
		a.win.Invalidate()
	}
}

// update 在主线程改状态并重绘所有窗口。
// 调用方可能在任意 goroutine（CLI 动作、轮询），所以整段都放到主线程，
// 连读取 a.win / a.bar 也不例外。
func (a *app) update(fn func()) {
	mygo.RunOnMain(func() {
		fn()
		a.invalidate()
	})
}

// ---------- CLI（仅动作时调用） ----------
//
// 合并成一个 exe 之后，面板不再拉起 awake.exe 子进程，而是直接调用本进程的
// dispatch：少了进程创建与管道往返，也不会再出现「找不到 awake.exe」。

func runCLI(args ...string) (string, error) {
	dbg("runCLI %s", strings.Join(args, " "))
	out, err := dispatch(args)
	dbg("runCLI done err=%v out=%s", err, strings.TrimSpace(out))
	return out, err
}

// runPanel 以托盘模式运行。startPage 是启动时要打开的页面（"" / "settings" / "log"）。
func runPanel(startPage string) {
	a := &app{}
	a.cfg = loadPanelConfig()
	healDisplayOffPending()
	a.snap = readSnapshot()
	a.debugToast = os.Getenv("AGENTAWAKE_DEMO_TOAST")
	a.startPage = startPage
	dbg("runPanel startPage=%q theme=%q", startPage, a.cfg.Theme)

	// 单实例：面板、托盘、任务栏胶囊都只应该有一份。
	mygo.App.SetName("AgentAwake")
	// handler 必须先于 RequestSingleInstanceLock 注册：锁一开始就起监听，
	// 晚注册会有一个「已监听但没有 handler」的窗口，转交的打开请求会丢。
	mygo.App.OnSecondInstance(func(args []string, _ string) {
		mygo.RunOnMain(func() {
			if !mygo.App.IsReady() {
				return // 启动瞬间：别在 UI 循环就绪前建窗口
			}
			if wantsSettings(args) {
				a.openSettings()
			} else {
				a.showPanel()
			}
		})
	})
	if !mygo.App.RequestSingleInstanceLock() {
		return // 参数已经转交给正在运行的实例
	}

	mygo.App.WhenReady(func() {
		// 托盘应用：窗口全关时不退出进程，保持托盘与胶囊常驻
		mygo.App.OnWindowAllClosed(func() {})

		initFrontend() // 内嵌 HTML/CSS
		mygo.Bind(Api{a: a})
		// 放开页面侧的 window.mygo.window.* 控制（beta.14 起默认不绑定，
		// 不绑时 setPosition 等调用报 "not bound"）。标题栏拖动本身在
		// Go 侧按物理像素轮询光标完成，不经页面调用。
		mygo.BindWindowControls()

		tray, err := mygo.NewTray(mygo.TrayOptions{
			ID:      "agentawake",
			Icon:    trayIcon(a.snap),
			ToolTip: trayTip(a.snap),
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "托盘创建失败:", err)
			dbg("托盘创建失败: %v", err)
		}
		a.tray = tray
		a.tray.OnClick(func() { a.showPanel() })
		a.tray.SetMenu(a.trayMenu())
		// 菜单打开时按最新保持状态重建：只有保持中才允许「立即息屏」
		a.tray.OnMenuWillOpen(func() { a.tray.SetMenu(a.trayMenu()) })

		a.updateBarState() // 先定好状态色再建窗口，避免首帧闪一下空闲灰
		// 系统「减少动画」：首帧也按它来，别先淡入一次再停
		a.barUI.still = mygo.Theme.Preferences().ReduceMotion
		a.ensureBar()
		logf("panel", "面板启动 %s：胶囊=%s", buildStamp(), a.barModeText())

		if a.startPage != "" {
			a.showPanel()
		}
		// startPage 为 "status" 时也打开：那是用户显式敲了 awake panel。

		go a.pollLoop()

		// 更新检查：恢复「跳过此版本」，再按设置决定要不要后台查。
		up.loadSkipped(a.cfg.SkippedUpdate)
		if a.cfg.AutoCheckUpdate {
			go up.loop()
		}
	})

	if err := mygo.App.Run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		dbg("App.Run 失败: %v", err)
		logf("panel", "UI 循环退出: %v", err)
		os.Exit(1)
	}
}

// trayMenu 构建托盘菜单（主线程调用）。
// 「立即息屏」只在保持中可选：没有生效租约时息屏会让系统按原设置睡过去。
func (a *app) trayMenu() *mygo.Menu {
	return mygo.NewMenu([]*mygo.MenuItem{
		{ID: "open", Label: "打开面板", Click: func(*mygo.MenuItem, *mygo.Window) { a.showPanel() }},
		{ID: "settings", Label: "设置", Click: func(*mygo.MenuItem, *mygo.Window) { a.openSettings() }},
		{ID: "log", Label: "打开日志", Click: func(*mygo.MenuItem, *mygo.Window) { openLog() }},
		{ID: "screenoff", Label: "立即息屏", Disabled: !a.snap.Holding, Click: func(*mygo.MenuItem, *mygo.Window) {
			go func() {
				out, err := runCLI("screenoff")
				logAction([]string{"screenoff"}, err, out)
			}()
		}},
		mygo.Separator(),
		{ID: "quit", Label: "退出", Click: func(*mygo.MenuItem, *mygo.Window) {
			a.quitting = true
			// App.Exit 直接销毁窗口、不触发 OnClose；位置要在这里自己存
			a.rememberPanelPos()
			logf("panel", "面板退出")
			mygo.App.Exit(0)
		}},
	})
}

// wantsSettings 判断转交过来的命令行是否要求直接打开设置页。
// 第二个实例收到的参数可能已经被剥掉前导横线（走的是内部的 "settings"），
// 两种写法都要认。
func wantsSettings(args []string) bool {
	for _, arg := range args {
		if strings.ToLower(strings.TrimLeft(arg, "-")) == "settings" {
			return true
		}
	}
	return false
}

// argsAfterPanel 把托盘相关的开关折成启动页面。
// 两种来源都要认：parseArgs 把 `--settings` 折成 `settings` 放进 trayFlag，
// 而 `awake panel --settings` 的 pos 里还带着原始写法。
// 注意 `panel` 本身只是「打开托盘」，不能一看到它就返回，否则同一条命令后面的
// --settings 会被漏掉。
func argsAfterPanel(args []string) string {
	page := "status"
	for _, arg := range args {
		switch strings.ToLower(strings.TrimLeft(arg, "-")) {
		case "settings":
			return "settings"
		case "log", "history":
			page = "log"
		}
	}
	return page
}

// pollLoop 只读本地文件与注册表，开销是微秒级；2 秒一次足够
// 快照没变时也要回主线程查面板 DPI：把面板从一台屏拖到另一台后，
// 窗口物理尺寸、系统建议矩形都由系统/mygo 处理，但 WebView2 的
// 光栅化缩放可能还停留在旧屏（表现为外框正常、里面内容比例不对、
// 发虚或留白）。DPI 变了就按同一 DIP 尺寸重设一次窗口，强制
// WebView2 用新屏的缩放重绘；没变时什么都不做。
func (a *app) pollLoop() {
	last := a.snap
	for {
		time.Sleep(2 * time.Second)
		snap := readSnapshot()
		changed := !sameSnapshot(last, snap)
		if changed {
			last = snap
		}
		mygo.RunOnMain(func() {
			if changed {
				structChanged := len(snap.Leases) != len(a.snap.Leases)
				a.snap = snap
				// 只有结构变化（租约增减）才作废实测高度；详情文本
				//（剩余时间倒计时）每分钟都在变，作废会让窗口在公式值
				// 和实测值之间来回跳。
				if structChanged {
					a.statusH = 0
				}
				if a.tray != nil {
					a.tray.SetIcon(trayIcon(snap), false)
					a.tray.SetToolTip(trayTip(snap))
				}
				a.updateBarState()
				a.syncBarSize()
				a.fitPanel()
				a.invalidate()
			}
			if a.checkPanelDpi() {
				a.fitPanelMode(true)
				a.invalidate()
			}
		})
	}
}

// checkPanelDpi 面板所在显示器的 DPI 变了返回 true（主线程调用）。
func (a *app) checkPanelDpi() bool {
	if a.win == nil {
		a.panelDPI = 0
		return false
	}
	h := a.win.NativeHandle()
	if h == 0 {
		return false
	}
	d, _, _ := procGetDpiForWindow.Call(h)
	if d == 0 {
		return false
	}
	changed := a.panelDPI != 0 && a.panelDPI != uint32(d)
	a.panelDPI = uint32(d)
	if a.panelDragging {
		return false // 拖动中：别和 dragLoop 抢窗口位置
	}
	return changed
}

const vkLButton = 0x01

type cursorPoint struct{ X, Y int32 }

func cursorPosPhys() (int, int, bool) {
	var p cursorPoint
	if r, _, _ := procGetCursorPos.Call(uintptr(unsafe.Pointer(&p))); r == 0 {
		return 0, 0, false
	}
	return int(p.X), int(p.Y), true
}

func leftButtonDown() bool {
	r, _, _ := procGetAsyncKeyState.Call(vkLButton)
	return uint16(r)&0x8000 != 0
}

// beginPanelDrag 标题栏被按下（主线程）：记下光标与窗口的物理起点并起拖动循环。
// 拖动按物理像素算：GetCursorPos 跨显示器连续，不受 DIP 锚点跳变影响。
func (a *app) beginPanelDrag() {
	if a.win == nil || a.panelDragging {
		return
	}
	h := a.win.NativeHandle()
	if h == 0 {
		return
	}
	cx, cy, ok := cursorPosPhys()
	if !ok {
		return
	}
	var rc rect4
	if r, _, _ := procGetWindowRect.Call(h, uintptr(unsafe.Pointer(&rc))); r == 0 {
		return
	}
	a.cancelHeightAnim() // 别让在途的高度补间和拖动抢窗口尺寸
	a.panelDragging = true
	go a.dragLoop(cx, cy, int(rc.L), int(rc.T))
}

// dragLoop 拖动轮询（后台线程）：约 8ms 回主线程挪一次窗口，松开左键结束。
func (a *app) dragLoop(cx0, cy0, wx0, wy0 int) {
	for {
		time.Sleep(8 * time.Millisecond)
		cont := false
		mygo.RunOnMain(func() { cont = a.dragStep(cx0, cy0, wx0, wy0) })
		if !cont {
			return
		}
	}
}

// dragStep 挪一次窗口（主线程）。返回 false 表示拖动结束。
// 直接按光标绝对位置挪：跟手最重要。位置和当前一致就不调
// SetWindowPos，省掉静止时的无谓 WM_MOVE。
func (a *app) dragStep(cx0, cy0, wx0, wy0 int) bool {
	if a.win == nil || !a.panelDragging {
		return false
	}
	if !leftButtonDown() {
		a.endPanelDrag()
		return false
	}
	cx, cy, ok := cursorPosPhys()
	if !ok {
		return true
	}
	h := a.win.NativeHandle()
	if h == 0 {
		return false
	}
	var rc rect4
	if r, _, _ := procGetWindowRect.Call(h, uintptr(unsafe.Pointer(&rc))); r == 0 {
		return true
	}
	tx, ty := wx0+cx-cx0, wy0+cy-cy0
	if tx == int(rc.L) && ty == int(rc.T) {
		return true
	}
	procSetWindowPos.Call(h, 0,
		uintptr(tx), uintptr(ty),
		0, 0, uintptr(swPNoSize|swPNoActivate|swPNoZorder))
	return true
}

// endPanelDrag 拖动结束（主线程）：存真实位置并套用拖动期间记下的高度。
func (a *app) endPanelDrag() {
	if !a.panelDragging {
		return
	}
	a.panelDragging = false
	a.rememberPanelPos()
	a.fitPanelMode(true)
	if a.page == pageSettings && a.settingsH > 0 && a.win != nil {
		a.setPanelHeight(a.settingsH, heightForce)
	}
}

// buildStamp 返回展示用的版本标记：发布版是 v0.1.0，开发版退化成
// 可执行文件的写入时间（如 1116-1530），一样能对上「你看到的是哪一版」。
func buildStamp() string {
	if version != "dev" {
		return version
	}
	return stampFromExe()
}

func stampFromExe() string {
	p, err := os.Executable()
	if err != nil {
		return "dev"
	}
	st, err := os.Stat(p)
	if err != nil {
		return "dev"
	}
	return st.ModTime().Format("0102-1504")
}

func trayIcon(s snapshot) []byte {
	switch {
	case !s.Holding && s.Err != "":
		return iconPNG16
	default:
		return iconPNG32
	}
}

func trayTip(s snapshot) string {
	if s.Holding {
		return fmt.Sprintf("AgentAwake %s：保持中（%d 个租约）", buildStamp(), activeCount(s.Leases))
	}
	return "AgentAwake " + buildStamp() + "：空闲"
}

// ---------- 面板窗口 ----------

func (a *app) showPanel() {
	// 先把最新状态读进来，避免首次显示时高度按旧状态算、内容溢出出现滚动条
	a.snap = readSnapshot()

	if a.win != nil {
		if a.winPending {
			return // 正在等首帧量高，马上就显示，不重复 Show
		}
		a.fitPanel()
		a.win.Show()
		a.win.Focus()
		a.bringPanelFront()
		return
	}
	// 胶囊由 mygo 原生 ui 绘制（barnative.go）；只有面板是网页
	startH := a.statusHeight()
	if a.startPage == "settings" {
		startH = settingsHeight // 内容页首帧高度，进页后 FitHeight 修正
	}
	if a.startPage == "log" {
		startH = logFixedHeight
	}
	// 窗口固定为最大高度，可见高度由窗口区域（SetWindowRgn）裁剪：
	// 高度动画只改区域，WebView2 视口尺寸不变、页面不重排，才能稳定 60fps。
	a.win = mygo.NewWindow(mygo.WindowOptions{
		Title:           "AgentAwake",
		URL:             "/",
		Width:           panelWidth,
		Height:          a.panelHeightLimit(),
		UseContentSize:  true,
		Frameless:       true,
		DisableResize:   true,
		AlwaysOnTop:     true, // 托盘打开的控制面板：置顶，避免被其他窗口盖住
		// 窗口底色与页面 --bg 一致
		BackgroundColor: panelBackground(a.cfg.Theme),
	})
	// 位置要在 OnClose 里存：OnClosed 触发时窗口句柄已清空（native=nil），
	// 那时再 GetWindowRect 拿不到东西。OnClose 在销毁前、句柄还有效。
	a.win.OnClose(func(*mygo.CloseEvent) { a.rememberPanelPos() })
	a.win.OnClosed(func() { a.cancelHeightAnim(); a.win = nil; a.winPending = false })
	a.shownAt = time.Now()
	if a.startPage == "log" {
		// 日志页固定高度，不需要等量高，直接显示
		a.setPanelHeight(logFixedHeight, heightImmediate)
		a.showPanelWindow()
	} else {
		// 先不显示：等页面首帧量好自然高度（FitHeight）再显示，
		// 避免先按公式高度闪一下、量到后又缩回去（回弹）。
		// 页面没回传时 900ms 兜底显示公式高度，不卡住开窗。
		a.winPending = true
		win := a.win
		go func() {
			time.Sleep(900 * time.Millisecond)
			mygo.RunOnMain(func() {
				if a.winPending && a.win == win {
					a.setPanelHeight(startH, heightImmediate)
					a.showPanelWindow()
				}
			})
		}()
	}
}

// showPanelWindow 真正把面板显示出来（主线程）：摆位、显示、前置。
// 摆位放在显示前，窗口以最终尺寸出现，不闪、不回弹。
func (a *app) showPanelWindow() {
	if a.win == nil {
		return
	}
	a.winPending = false
	a.placePanel()
	a.win.Show()
	a.win.Focus()
	a.bringPanelFront()

	// 网页窗口创建后句柄可能还没就绪，稍后补一次定位+前置
	go func() {
		time.Sleep(450 * time.Millisecond)
		mygo.RunOnMain(func() {
			if a.winPending {
				return
			}
			a.placePanel()
			a.bringPanelFront()
		})
	}()
}

// placePanel 首次打开时居中；之后沿用用户自己拖到的位置。
// 保存的位置可能来自已拔掉的显示器，此时退回居中，避免面板跑到屏幕外。
func (a *app) placePanel() {
	if a.win == nil {
		return
	}
	h := a.win.NativeHandle()
	if h == 0 {
		return
	}
	var rc struct{ L, T, R, B int32 }
	if r, _, _ := procGetWindowRect.Call(h, uintptr(unsafe.Pointer(&rc))); r == 0 {
		return
	}
	w := int(rc.R - rc.L)
	// 窗口本身固定为最大高度，居中与可见性判断要用当前可见高度（区域高度）
	vis := a.animApplied
	if a.animActive && a.animTarget > 0 {
		vis = a.animTarget
	}
	if vis <= 0 {
		vis = a.statusHeight()
	}
	hh := scaledPx(vis, panelDPI(h))

	x, y := 0, 0
	if (a.cfg.PanelX != 0 || a.cfg.PanelY != 0) && panelOnScreen(a.cfg.PanelX, a.cfg.PanelY, w, hh) {
		x, y = a.cfg.PanelX, a.cfg.PanelY
	} else {
		cw, _, _ := procGetSystemMetrics.Call(0) // SM_CXSCREEN
		ch, _, _ := procGetSystemMetrics.Call(1) // SM_CYSCREEN
		x = (int(cw) - w) / 2
		y = (int(ch) - hh) / 2
		if y < 0 {
			y = 0
		}
	}
	procSetWindowPos.Call(h, hwndInsertAfter, uintptr(x), uintptr(y), 0, 0,
		uintptr(swPNoSize|swPNoActivate))
}

// panelOnScreen 判断窗口左上角是否还落在虚拟桌面里（至少留 120×80 可见）
func panelOnScreen(x, y, w, h int) bool {
	sm := func(i int) int {
		v, _, _ := procGetSystemMetrics.Call(uintptr(i))
		return int(int32(v))
	}
	vx, vy := sm(76), sm(77) // SM_XVIRTUALSCREEN / SM_YVIRTUALSCREEN
	vw, vh := sm(78), sm(79) // SM_CXVIRTUALSCREEN / SM_CYVIRTUALSCREEN
	if vw <= 0 || vh <= 0 {
		return true
	}
	if w > vw {
		w = vw
	}
	if h > vh {
		h = vh
	}
	return x+min(w, 120) > vx && x < vx+vw && y+min(h, 80) > vy && y < vy+vh
}

// rememberPanelPos 关闭时记住用户放的位置
func (a *app) rememberPanelPos() {
	if a.win == nil {
		return
	}
	h := a.win.NativeHandle()
	if h == 0 {
		return
	}
	var rc struct{ L, T, R, B int32 }
	if r, _, _ := procGetWindowRect.Call(h, uintptr(unsafe.Pointer(&rc))); r == 0 {
		return
	}
	a.cfg.PanelX = int(rc.L)
	a.cfg.PanelY = int(rc.T)
	savePanelConfig(a.cfg)
}

// openSettings 打开面板并切到设置页
func (a *app) openSettings() {
	if a.win == nil {
		a.startPage = "settings"
		a.showPanel()
		return
	}
	a.pendingSettings = true // 前端下次轮询会切页
	if a.winPending {
		return // 等首帧量高后显示（页面会切到设置页并自适应高度）
	}
	a.win.Show()
	a.win.Focus()
	a.bringPanelFront()
}

// bringPanelFront 强制把面板提到前台。
// Windows 会阻止后台进程抢前台，经典解法：临时 AttachThreadInput 到前台线程再抢。
func (a *app) bringPanelFront() {
	if a.win == nil {
		return
	}
	h := a.win.NativeHandle()
	dbg("bringPanelFront hwnd=%d", h)
	if h == 0 {
		return
	}

	// 两次都用 HWND_TOPMOST：窗口本来就是 AlwaysOnTop，先降成普通窗再升回去
	// 会闪一下（尤其开窗后 450ms 补前置时正赶上高度动画）。直接抬到置顶层顶端即可。
	procSetWindowPos.Call(h, hwndTopmost, 0, 0, 0, 0, uintptr(swPNoMove|swPNoSize|swPNoActivate))
	procBringWindowToTop.Call(h)

	fg, _, _ := procGetForegroundWindow.Call()
	if fg != 0 && uintptr(fg) != h {
		var fgPid uint32
		fgThread, _, _ := procGetWindowThreadProcessId.Call(fg, uintptr(unsafe.Pointer(&fgPid)))
		selfThread, _, _ := procGetCurrentThreadId.Call()
		if fgThread != 0 && fgThread != selfThread {
			procAttachThreadInput.Call(selfThread, fgThread, 1)
			procSetForegroundWindow.Call(h)
			procAttachThreadInput.Call(selfThread, fgThread, 0)
		}
	} else {
		procSetForegroundWindow.Call(h)
	}
	dbg("foreground requested")
}

// dbg 调试日志（仅设置环境变量时写文件）
func dbg(format string, args ...any) {
	if os.Getenv("AGENTAWAKE_DEBUG") == "" {
		return
	}
	f, err := os.OpenFile(os.TempDir()+`\agentawake-panel.log`, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().Format("15:04:05.000"), fmt.Sprintf(format, args...))
}

func secs(v int) string {
	switch {
	case v < 0:
		return "—"
	case v == 0:
		return "从不"
	case v >= 3600 && v%3600 == 0:
		return fmt.Sprintf("%d 小时", v/3600)
	case v >= 60:
		return fmt.Sprintf("%d 分钟", v/60)
	default:
		return fmt.Sprintf("%d 秒", v)
	}
}

func spanText(d time.Duration) string {
	if d <= 0 {
		return "已到期"
	}
	if d >= 2*time.Hour {
		return fmt.Sprintf("%d 小时 %d 分", int(d.Hours()), int(d.Minutes())%60)
	}
	if d >= time.Minute {
		return fmt.Sprintf("%d 分", int(d.Minutes())+1)
	}
	return fmt.Sprintf("%d 秒", int(d.Seconds())+1)
}

func (a *app) statusLabel() string {
	if a.snap.Err != "" && !a.snap.Holding {
		return "出错"
	}
	if a.snap.Holding {
		return "保持中"
	}
	return "空闲"
}

// sameSnapshot 判断两次状态是否一致（只比会影响界面显示的部分）
func sameSnapshot(a, b snapshot) bool {
	if a.Holding != b.Holding || len(a.Leases) != len(b.Leases) || a.Err != b.Err {
		return false
	}
	if a.Power != b.Power || a.SupervisorPID != b.SupervisorPID {
		return false
	}
	for i := range a.Leases {
		x, y := a.Leases[i], b.Leases[i]
		// 比 leaseDetailText 用到的字段：详情文本变了必须让界面跟着刷新
		if x.ID != y.ID || x.Active != y.Active || x.Name != y.Name || x.Mode != y.Mode ||
			x.Key != y.Key || x.Remaining != y.Remaining ||
			x.PID != y.PID || x.ProcessName != y.ProcessName || x.MaxUntil != y.MaxUntil {
			return false
		}
		// 定时租约的剩余时间：平时按分钟比较，最后一分钟按秒，倒计时才动
		if x.Mode == "deadline" {
			if x.Remaining < 2*time.Minute || y.Remaining < 2*time.Minute {
				if int(x.Remaining.Seconds()) != int(y.Remaining.Seconds()) {
					return false
				}
			} else if int(x.Remaining.Minutes()) != int(y.Remaining.Minutes()) {
				return false
			}
		}
	}
	return true
}
