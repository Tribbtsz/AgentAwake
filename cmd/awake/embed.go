package main

// embed.go — 把任务胶囊小窗嵌入任务栏（Shell_TrayWnd 的子窗口）
//
// 原理与 TrafficMonitor 相同：SetParent 到 Shell_TrayWnd，
// SetWindowPos 摆到任务栏内空白区。Windows 11 的任务栏左侧是开始/搜索/
// 运行应用图标区，右侧是系统托盘区，中间是空白，我们把小窗放在中间偏右。
//
// 风险与兜底（都在 watchTaskbar 里处理）：
//   · explorer.exe 重启会重建任务栏 → 轮询发现父窗口变了/没了 → 重新嵌入
//   · 嵌入失败（系统改动、权限）→ 自动退回「任务栏上方」模式，绝不消失

import (
	"fmt"
	"math"
	"syscall"
	"time"
	"unsafe"

	"github.com/egoist/mygo"
	"golang.org/x/sys/windows"
)

// kernel32 在 win.go 已经声明过，这里不再重复。
var (
	user32                           = windows.NewLazySystemDLL("user32.dll")
	gdi32                            = windows.NewLazySystemDLL("gdi32.dll")
	shell32                          = windows.NewLazySystemDLL("shell32.dll")
	procSHQueryUserNotificationState = shell32.NewProc("SHQueryUserNotificationState")
	procFindWindow                   = user32.NewProc("FindWindowW")
	procFindWindowEx                 = user32.NewProc("FindWindowExW")
	procSetParent                    = user32.NewProc("SetParent")
	procSetWindowPos                 = user32.NewProc("SetWindowPos")
	procGetWindowLongPtr             = user32.NewProc("GetWindowLongPtrW")
	procSetWindowLongPtr             = user32.NewProc("SetWindowLongPtrW")
	procGetClassName                 = user32.NewProc("GetClassNameW")
	procGetWindowText                = user32.NewProc("GetWindowTextW")
	procGetWindowRect                = user32.NewProc("GetWindowRect")
	procGetClientRect                = user32.NewProc("GetClientRect")
	procIsWindowVisible              = user32.NewProc("IsWindowVisible")
	procWindowFromPoint              = user32.NewProc("WindowFromPoint")
	procSetForegroundWindow          = user32.NewProc("SetForegroundWindow")
	procBringWindowToTop             = user32.NewProc("BringWindowToTop")
	procGetSystemMetrics             = user32.NewProc("GetSystemMetrics")
	procGetForegroundWindow          = user32.NewProc("GetForegroundWindow")
	procGetWindowThreadProcessId     = user32.NewProc("GetWindowThreadProcessId")
	procAttachThreadInput            = user32.NewProc("AttachThreadInput")
	procGetCurrentThreadId           = kernel32.NewProc("GetCurrentThreadId")
	procGetAncestor                  = user32.NewProc("GetAncestor")
	procGetDC                        = user32.NewProc("GetDC")
	procReleaseDC                    = user32.NewProc("ReleaseDC")
	procGetPixel                     = gdi32.NewProc("GetPixel")
	procGetDpiForWindow              = user32.NewProc("GetDpiForWindow")
	procMonitorFromWindow            = user32.NewProc("MonitorFromWindow")
	procGetMonitorInfo               = user32.NewProc("GetMonitorInfoW")
	procGetDpiForMonitor             = windows.NewLazySystemDLL("shcore.dll").NewProc("GetDpiForMonitor")
	procGetCursorPos                 = user32.NewProc("GetCursorPos")
	procGetAsyncKeyState             = user32.NewProc("GetAsyncKeyState")
	procCreateRoundRectRgn           = gdi32.NewProc("CreateRoundRectRgn")
	procSetWindowRgn                 = user32.NewProc("SetWindowRgn")
)

const gaRoot = 2 // GA_ROOT

const (
	// x64 上 HWND 是 64 位：TOPMOST/NOTOPMOST 必须写成 -1 / -2 的全 64 位形式，
	// 用 0xFFFFFFFF 会被 SetWindowPos 判为「无效窗口句柄」而直接失败。
	hwndTopmost    uintptr = ^uintptr(0) // HWND_TOPMOST (-1)
	hwndNotTopmost uintptr = ^uintptr(1) // HWND_NOTOPMOST (-2)
)

const (
	swPNoZorder      = 0x0004
	swPNoActivate    = 0x0010
	swPShowWindow    = 0x0040
	swPNoMove        = 0x0002
	swPNoSize        = 0x0001
	swPNoOwnerZorder = 0x0200
	swPFrameChanged  = 0x0020
	gwlStyle         = -16
	gwlExStyle       = -20
	wsChild          = 0x40000000
	wsPopUp          = 0x80000000
	wsExToolWindow   = 0x00000080
	hwndInsertAfter  = 0 // HWND_TOP
)

func findWindow(class string) uintptr {
	ptr, err := syscall.UTF16PtrFromString(class)
	if err != nil {
		return 0
	}
	h, _, _ := procFindWindow.Call(uintptr(unsafe.Pointer(ptr)), 0)
	return h
}

// findTrayHost 找任务栏主窗口。Win11 仍叫 Shell_TrayWnd。
func findTrayHost() uintptr {
	return findWindow("Shell_TrayWnd")
}

// taskbarRect 取任务栏窗口的屏幕矩形（物理像素）
func taskbarRect() (left, top, right, bottom int, ok bool) {
	h := findTrayHost()
	if h == 0 {
		return 0, 0, 0, 0, false
	}
	var rc struct{ L, T, R, B int32 }
	r, _, _ := procGetWindowRect.Call(h, uintptr(unsafe.Pointer(&rc)))
	if r == 0 {
		return 0, 0, 0, 0, false
	}
	return int(rc.L), int(rc.T), int(rc.R), int(rc.B), true
}

type rect4 struct{ L, T, R, B int32 }

type monitorInfoW struct {
	Size  uint32
	Mon   rect4
	Work  rect4
	Flags uint32
	Name  [32]uint16
}

const monitorDefaultToNearest = 2

// monitorPhys 取显示器的物理矩形与 DPI（不经调用进程的 DPI 虚拟化，
// 本程序清单是 PerMonitorV2，返回值即真实值）。
func monitorPhys(hmon uintptr) (mon, work rect4, dpi uint32, ok bool) {
	if hmon == 0 {
		return rect4{}, rect4{}, 0, false
	}
	var mi monitorInfoW
	mi.Size = uint32(unsafe.Sizeof(mi))
	if r, _, _ := procGetMonitorInfo.Call(hmon, uintptr(unsafe.Pointer(&mi))); r == 0 {
		return rect4{}, rect4{}, 0, false
	}
	var dx, dy uint32
	procGetDpiForMonitor.Call(hmon, 0, uintptr(unsafe.Pointer(&dx)), uintptr(unsafe.Pointer(&dy)))
	return mi.Mon, mi.Work, dx, true
}

// windowMonitorPhys 取窗口所在显示器的物理信息。
func windowMonitorPhys(hwnd uintptr) (mon, work rect4, dpi uint32, ok bool) {
	if hwnd == 0 {
		return rect4{}, rect4{}, 0, false
	}
	h, _, _ := procMonitorFromWindow.Call(hwnd, monitorDefaultToNearest)
	return monitorPhys(h)
}

// taskbarMonitor 返回任务栏所在显示器的信息：物理矩形、DPI，以及 mygo
// 屏幕 DIP 空间里该显示器的 Bounds。胶囊摆位必须以任务栏所在显示器
// 为准——窗口当前所在的显示器可能是另一台（开机枚举期间、显示器热插拔），
// 用窗口自己的 DPI 算任务栏坐标，两台屏缩放不同时位置和尺寸都会错。
func taskbarMonitor() (mon rect4, scale float64, dipBounds mygo.Rectangle, ok bool) {
	tray := findTrayHost()
	if tray == 0 {
		return rect4{}, 0, mygo.Rectangle{}, false
	}
	hmon, _, _ := procMonitorFromWindow.Call(tray, monitorDefaultToNearest)
	m, _, dpi, good := monitorPhys(hmon)
	if !good || dpi == 0 {
		return rect4{}, 0, mygo.Rectangle{}, false
	}
	scale = float64(dpi) / 96
	for _, d := range mygo.Screen.Displays() {
		if d.ID == int64(hmon) {
			return m, scale, d.Bounds, true
		}
	}
	// mygo 的枚举里没找到（枚举抖动时可能）：用其 DIP 空间的定义补算——
	// 显示器 DIP 原点 = 物理原点 × 96 / 全屏最小 DPI。
	minScale := scale
	for _, d := range mygo.Screen.Displays() {
		if d.ScaleFactor > 0 && d.ScaleFactor < minScale {
			minScale = d.ScaleFactor
		}
	}
	originX := int(math.Round(float64(m.L) * 96 / (minScale * 96)))
	originY := int(math.Round(float64(m.T) * 96 / (minScale * 96)))
	b := mygo.Rectangle{
		X:      originX,
		Y:      originY,
		Width:  int(math.Round(float64(m.R-m.L) / scale)),
		Height: int(math.Round(float64(m.B-m.T) / scale)),
	}
	return m, scale, b, true
}

// windowWorkHeightDip 窗口所在显示器的工作区高（DIP），给面板高度上限用。
// 面板可以被拖到副屏，按主屏算上限会把窗口撑出副屏或压得过矮。
func windowWorkHeightDip(hwnd uintptr) int {
	_, work, dpi, ok := windowMonitorPhys(hwnd)
	if !ok || dpi == 0 {
		return 0
	}
	return int(float64(work.B-work.T) * 96 / float64(dpi))
}

// embedIntoTaskbar 把窗口挂进任务栏并摆位。成功返回 true。
func (a *app) embedIntoTaskbar() bool {
	if a.bar == nil {
		return false
	}
	tray := findTrayHost()
	if tray == 0 {
		return false
	}
	hwnd := a.bar.NativeHandle()
	if hwnd == 0 {
		return false
	}

	// 已经是它的子窗口就不用再 SetParent（explorer 重启后父窗口变化时再挂）
	if parent := getParent(hwnd); parent == tray {
		return a.positionInTaskbar()
	}

	// 先改成 child 风格再 SetParent，避免焦点/激活怪象
	style := getWindowLong(hwnd, gwlStyle)
	setWindowLong(hwnd, gwlStyle, (style&^wsPopUp)|wsChild)
	ok := setParent(hwnd, tray)
	if !ok {
		// 失败恢复弹出风格
		setWindowLong(hwnd, gwlStyle, style)
		return false
	}

	a.embedded = true
	return a.positionInTaskbar()
}

// positionInTaskbar 在任务栏内摆位。
// 关键：SetParent 之后窗口是任务栏的子窗口，SetWindowPos 的坐标是
// 相对父窗口客户区的（左上角为 0,0），不是屏幕坐标。
// 摆位 = 默认位置（居左，避开左侧按钮区） + 用户偏移（offsetX，滑条调节）。
func (a *app) positionInTaskbar() bool {
	if a.bar == nil {
		return false
	}
	tray := findTrayHost()
	if tray == 0 {
		return false
	}
	var rc struct{ L, T, R, B int32 }
	if r, _, _ := procGetClientRect.Call(tray, uintptr(unsafe.Pointer(&rc))); r == 0 {
		return false
	}
	clientW := int(rc.R - rc.L)
	clientH := int(rc.B - rc.T)
	if clientH <= 0 {
		return false
	}

	barW, barH := a.currentBarSize()
	// 任务栏内容尺寸即物理像素；窗口尺寸和坐标按主屏 ScaleFactor 从 DIP 换算
	scale := 1.0
	if d := mygo.Screen.PrimaryDisplay(); d.ScaleFactor > 0 {
		scale = float64(d.ScaleFactor)
	}
	physW := int(float64(barW) * scale)
	physH := int(float64(barH) * scale)
	if physH > clientH {
		physH = clientH - 4
	}

	// 默认位置：左侧按钮区（开始+搜索+任务视图）约 220 逻辑像素，再留 8px 边距
	defaultX := int(220*scale) + int(8*scale)
	// 用户偏移也是逻辑像素，同样换算
	userX := int(float64(a.cfg.OffsetX) * scale)

	x := defaultX + userX
	// clamp 在任务栏客户区内
	if x < 0 {
		x = 0
	}
	if x+physW > clientW {
		x = clientW - physW
	}
	y := (clientH - physH) / 2
	if y < 0 {
		y = 0
	}

	r1, _, _ := procSetWindowPos.Call(
		a.bar.NativeHandle(), hwndInsertAfter,
		uintptr(x), uintptr(y),
		uintptr(physW), uintptr(physH),
		// 这里不能用 SWP_NOZORDER：那会让 HWND_TOP 失效，窗口被压在任务栏
		// 自己的 XAML 合成层下面，位置对但看不见。
		uintptr(swPNoActivate|swPShowWindow),
	)
	return r1 != 0
}

// keepOnTop 保持任务栏胶囊可见，但任务栏被自动隐藏或前台全屏时收起。
// 每 300ms 回到主线程检查一次（开销只有几个 Win32 调用）。
func (a *app) keepOnTop() {
	tick := 0
	for {
		time.Sleep(300 * time.Millisecond)
		tick++
		drift := tick%4 == 0
		// 三件事都只在主线程做，合并成一次 RunOnMain，少一半跨线程调度。
		mygo.RunOnMain(func() {
			a.syncBarPresence()
			// 呼吸停掉之后没有绘制帧，靠这个 300ms 轮询发现「人回来了」
			a.resumeBarGlow()
			// 位置漂移检查 1.2s 一次就够（唤醒后一两秒内归位，用户无感），
			// 它比可见性检查多几次 Win32 调用，不必 300ms 一次。
			if drift {
				a.checkBarDrift()
			}
		})
	}
}

// syncBarPresence 根据任务栏/前台状态显示或收起胶囊
// 收起要连续两次（约 600ms）判定为「该收起」才执行：开机时显示器反复
// 枚举、explorer 重建任务栏，任务栏矩形会在几百毫秒内来回抖动，
// 单次判定就显隐会肉眼可见地疯狂闪；真自动隐藏/全屏时晚 0.6s 收起无感。
func (a *app) syncBarPresence() {
	if a.bar == nil || !a.cfg.ShowBar || !a.overTaskbar {
		return
	}
	if a.barSuppressed {
		a.barHideStreak = 0
		if barShouldShow() {
			a.barSuppressed = false
			a.applyPosition()
			a.showBar()
		}
		return
	}
	if !barShouldShow() {
		a.barHideStreak++
		if a.barHideStreak >= 2 {
			a.barSuppressed = true
			a.barHideStreak = 0
			a.bar.Hide()
		}
		return
	}
	a.barHideStreak = 0
	h := a.bar.NativeHandle()
	if h == 0 || !isWindowVisible(h) {
		return
	}
	if isOccluded(h) {
		dbg("胶囊被遮挡，重申 topmost")
		procSetWindowPos.Call(h, hwndTopmost, 0, 0, 0, 0,
			uintptr(swPNoMove|swPNoSize|swPNoActivate))
	}
}

// checkBarDrift 位置与尺寸校正：休眠唤醒、开机枚举、显示器热插拔之后
// 任务栏可能重建/改变高度或 DPI，胶囊会停在旧坐标、变错尺寸
// （表现为浮在任务栏上方，或被缩成一条）。在 DIP 空间和目标矩形比一次，
// 位置或尺寸偏了才重摆；正常时不调用 SetWindowPos。
//
// 注意尺寸也必须比：以前只比位置、还拿窗口当前尺寸当目标尺寸，
// 跨屏时被 WM_DPICHANGED 按比例缩放过的错误尺寸就被当成正确值
// 永久保留下来（开机时反复切换主屏会把胶囊越缩越小）。
func (a *app) checkBarDrift() {
	if a.bar == nil || !a.cfg.ShowBar || !a.overTaskbar || a.barSuppressed {
		return
	}
	h := a.bar.NativeHandle()
	if h == 0 || !isWindowVisible(h) {
		return
	}
	want, ok := a.barTargetDipRect()
	if !ok {
		return
	}
	got := a.bar.Bounds()
	if absDiff(got.X, want.X) > 1 || absDiff(got.Y, want.Y) > 1 ||
		absDiff(got.Width, want.Width) > 1 || absDiff(got.Height, want.Height) > 1 {
		dbg("胶囊漂移 got=%v want=%v，重新摆位", got, want)
		a.positionOverTaskbar()
	}
}

func absDiff(a, b int) int {
	if a < b {
		return b - a
	}
	return a - b
}

// barShouldShow 任务栏被自动隐藏（只剩几像素）、或前台是全屏应用/演示模式时，
// 胶囊不应该浮在上面。
func barShouldShow() bool {
	l, t, r, b, ok := taskbarRect()
	if !ok {
		return false
	}
	if r-l < 8 || b-t < 8 {
		return false
	}
	return !shellBusy()
}

// shellBusy 前台全屏 / 演示模式：Windows 自己的通知状态查询
func shellBusy() bool {
	var state int32
	r, _, _ := procSHQueryUserNotificationState.Call(uintptr(unsafe.Pointer(&state)))
	if r != 0 {
		return false // 查询失败时按正常处理，不隐藏
	}
	switch state {
	case 2, 3, 4: // QUNS_BUSY / QUNS_RUNNING_D3D_FULL_SCREEN / QUNS_PRESENTATION_MODE
		return true
	}
	return false
}

// isOccluded 判断窗口中心点是否被别的窗口盖住。
// 注意 WindowFromPoint 返回的是盖在那里的**最子级**窗口（我们的胶囊是
// MyGoSurface 子窗口），所以要用 GetAncestor 取根窗口再比。
func isOccluded(h uintptr) bool {
	var rc struct{ L, T, R, B int32 }
	if r, _, _ := procGetWindowRect.Call(h, uintptr(unsafe.Pointer(&rc))); r == 0 {
		return false
	}
	at := windowFromPoint((rc.L+rc.R)/2, (rc.T+rc.B)/2)
	if at == 0 {
		return false
	}
	root, _, _ := procGetAncestor.Call(at, gaRoot)
	return root != h && at != h
}

// windowFromPoint 取屏幕点上的窗口。注意 POINT 是**按值**传的（x64 一个
// 寄存器，32 位下两个 DWORD）；传指针会让 API 读到垃圾坐标，结果永远判成
// 「被遮挡」。
func windowFromPoint(x, y int32) uintptr {
	if unsafe.Sizeof(uintptr(0)) == 8 {
		r, _, _ := procWindowFromPoint.Call(uintptr(uint32(x)) | uintptr(uint32(y))<<32)
		return r
	}
	r, _, _ := procWindowFromPoint.Call(uintptr(uint32(x)), uintptr(uint32(y)))
	return r
}

func isWindowVisible(hwnd uintptr) bool {
	r, _, _ := procIsWindowVisible.Call(hwnd)
	return r != 0
}

// barTargetDipRect 计算覆盖模式下胶囊的目标矩形，mygo 屏幕 DIP 空间。
// 位置校正和实际摆位共用同一套公式，避免两处计算漂移。
//
// 关键：缩放取任务栏所在显示器的 DPI，而不是窗口当前所在显示器的。
// 窗口不在任务栏那台屏上时（开机、热插拔），拿窗口 DPI 算任务栏坐标
// 会把位置和尺寸按另一台屏的比例算错；随后跨屏移动触发 WM_DPICHANGED，
// 系统再按比例缩放一次，错误被放大、固化。
func (a *app) barTargetDipRect() (mygo.Rectangle, bool) {
	if a.bar == nil {
		return mygo.Rectangle{}, false
	}
	l, t, r, b, ok := taskbarRect()
	if !ok {
		return mygo.Rectangle{}, false
	}
	if b-t > r-l {
		return mygo.Rectangle{}, false // 垂直任务栏不适用
	}
	mon, scale, dipBounds, ok := taskbarMonitor()
	if !ok || scale <= 0 {
		return mygo.Rectangle{}, false
	}
	// 任务栏矩形换到 DIP（以显示器左上角为锚，与 mygo 的 dipSpace 一致）
	tbL := dipBounds.X + int(math.Round(float64(int(l)-int(mon.L))/scale))
	tbT := dipBounds.Y + int(math.Round(float64(int(t)-int(mon.T))/scale))
	tbR := dipBounds.X + int(math.Round(float64(int(r)-int(mon.L))/scale))
	tbB := dipBounds.Y + int(math.Round(float64(int(b)-int(mon.T))/scale))

	barW, barH := a.currentBarSize()
	w, h := barW, barH
	if h > tbB-tbT {
		h = tbB - tbT
	}
	if h < 1 {
		return mygo.Rectangle{}, false
	}
	// 默认位置：左侧按钮区（开始+搜索+任务视图）约 220 DIP，再留 8 边距
	x := tbL + 220 + 8 + a.cfg.OffsetX
	if x < tbL {
		x = tbL
	}
	if x+w > tbR {
		x = tbR - w
	}
	if x < tbL {
		x = tbL
	}
	y := tbT + (tbB-tbT-h)/2
	return mygo.Rectangle{X: x, Y: y, Width: w, Height: h}, true
}

// positionOverTaskbar 覆盖模式：窗口保持顶层，直接贴在任务栏的空白区域上。
// 比 SetParent 稳妥：不改父子关系，MyGo 的 GPU 绘制面不会被破坏。
// 视觉上和「嵌在任务栏里」一样，因为它正好盖住任务栏的一条空白带。
//
// 走 mygo 的 SetBounds 而不是裸 SetWindowPos：SetBounds 内部在调用期间
// 标记了「正在摆位」，WM_DPICHANGED 会保留我们给的矩形；裸调用时
// mygo 的窗口过程会改用系统建议矩形，把尺寸按新旧 DPI 之比再缩放
// 一次——跨屏（或开机反复枚举显示器）时胶囊就被越缩越小。
func (a *app) positionOverTaskbar() bool {
	if a.bar == nil {
		return false
	}
	want, ok := a.barTargetDipRect()
	if !ok {
		return false
	}
	a.bar.SetBounds(want)
	dbg("positionOverTaskbar -> %v (bounds now %v)", want, a.bar.Bounds())
	return true
}

// windowRectText 打印窗口矩形，便于排查摆位问题
func windowRectText(h uintptr) string {
	var rc struct{ L, T, R, B int32 }
	if r, _, _ := procGetWindowRect.Call(h, uintptr(unsafe.Pointer(&rc))); r == 0 {
		return "GetWindowRect failed"
	}
	return fmt.Sprintf("%d,%d-%d,%d (%dx%d)", rc.L, rc.T, rc.R, rc.B, rc.R-rc.L, rc.B-rc.T)
}

func getParent(hwnd uintptr) uintptr {
	p, _, _ := user32.NewProc("GetParent").Call(hwnd)
	return p
}

func setParent(child, parent uintptr) bool {
	r, _, _ := procSetParent.Call(child, parent)
	return r != 0
}

func getWindowLong(hwnd uintptr, index int) uintptr {
	r, _, _ := procGetWindowLongPtr.Call(hwnd, uintptr(index))
	return r
}

func setWindowLong(hwnd uintptr, index int, value uintptr) uintptr {
	r, _, _ := procSetWindowLongPtr.Call(hwnd, uintptr(index), value)
	return r
}

// watchTaskbar 后台守护：explorer 重启后重新嵌入；彻底失败则退回覆盖模式
func (a *app) watchTaskbar() {
	for {
		time.Sleep(3 * time.Second)
		mygo.RunOnMain(a.checkTaskbar)
	}
}

// checkTaskbar 检查嵌入关系是否还在（主线程）
func (a *app) checkTaskbar() {
	if a.bar == nil || !a.embedded {
		return
	}
	hwnd := a.bar.NativeHandle()
	if hwnd == 0 {
		return
	}
	tray := findTrayHost()
	if tray == 0 {
		return // explorer 还没起来，继续等
	}
	if getParent(hwnd) == tray {
		return
	}
	// 任务栏被重建：重新嵌入
	style := getWindowLong(hwnd, gwlStyle)
	setWindowLong(hwnd, gwlStyle, (style&^wsPopUp)|wsChild)
	if setParent(hwnd, tray) && a.positionInTaskbar() {
		return
	}
	// 重挂失败 → 退回覆盖模式（与默认模式一致）
	a.embedded = false
	a.overTaskbar = true
	setWindowLong(hwnd, gwlStyle, (style&^wsChild)|wsPopUp)
	a.positionOverTaskbar()
	if a.cfg.ShowBar && barShouldShow() {
		a.barSuppressed = false
		a.showBar()
	}
	fmt.Println("[AgentAwake] 任务栏嵌入失效，已退回覆盖模式")
	dbg("任务栏嵌入失效，已退回覆盖模式")
	logf("panel", "任务栏嵌入失效，已退回覆盖模式")
}
