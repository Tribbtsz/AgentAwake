package main

// barnative.go — 任务栏胶囊：mygo 原生 ui 绘制
//
// 为什么改：胶囊是常驻的，而网页版会一直养着 WebView2 的 browser / GPU /
// network / storage / crashpad 五个进程（实测约 150 MB 私有内存，即使面板
// 关着）。改成原生绘制后，桌面态不再拉起 WebView2，只有打开面板才有那棵树。
//
// 视觉与原来的 bar.html 对齐：26 高 / 圆角 13 / 内边距 12 / 间距 6 /
// 竖向渐变（白 0.12→0.065→0.04 叠在 #2b2f37 上；保持中换成绿色系）。
// 呼吸是一条余弦曲线（1.6s），跑在「只重绘、不重建」的绘制帧上（20fps）：
// 每帧只画一个半透明绿色圆角矩形，文字排版不重来。
//
// 线程：barUI 只在主线程读写。mygo 1.0 的视图只在窗口打开时跑一次，
// 状态、文案、尺寸与淡入都交给信号驱动；呼吸仍然只走绘制帧。

import (
	"math"
	"time"
	"unsafe"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

const (
	// 与旧 bar.html 一致：窗口 32 高，胶囊 26 高、两侧留 8、圆角 13、内边距 12、间距 6
	barHeight  = 32
	pillHeight = 26
	pillInset  = 8
	pillPadX   = 12
	pillGap    = 6

	// 原生文字比网页版的宽度估算略宽（网页版其实靠文字轻微溢出内边距凑合）。
	// 实测「空闲」「保持中」两种状态，原公式各差 20px，这里补齐，宁可多一点
	// 内边距也不能把字挤出去。
	barNativePad = 20

	// 呼吸：余弦曲线，周期 1.6s；用「只重绘不重建」的绘制帧跑（20fps），
	// 每次只是画一个绿色圆角矩形，比整棵 view 重建便宜一个数量级。
	barBreathPeriod = 1600 * time.Millisecond
	barGlowFPS      = 20

	// 呼吸的深浅：那一层绿色的有效不透明度（0 = 不叠，1 = 纯绿）。
	// barGlowLow 是静态绿（关掉呼吸时就是这个值），barGlowHigh 是峰值。
	// 两者的间距就是肉眼看到的颜色变化幅度，想更明显就拉开。
	barGlowLow  = 0.09
	barGlowHigh = 0.46

	// 超过这么久没有键鼠输入就不再刷呼吸帧：屏幕多半已经黑了，
	// 没人看的时候还以 20fps 空转纯属浪费电。任何输入都会让它恢复。
	barGlowIdle = 2 * time.Minute
)

const (
	barIdle = iota
	barOn
	barErr
)

// barUI 是胶囊的界面状态，只在主线程读写。
// 1.0 的视图只跑一次，变化的值必须放进信号，否则界面会停在首帧。
type barUI struct {
	kind   int     // barIdle / barOn / barErr
	appear float32 // 出现动画的进度 0→1（1 = 完全显示）
	anim   int     // 出现动画的序号：新的动画让旧的停下
	sig    string  // 当前文案签名（label|count），状态没变就不重建
	// still 是系统「减少动画」偏好，由 Effect 跟随；
	// 开启时只保留静态绿色，不呼吸。
	still bool
	// clicks 记录点击次数，供测试断言（生产里没有意义）
	clicks int
	// glowFrames 是呼吸绘制帧的计数，只在调试时用来核对帧率
	glowFrames int
	// builds 是 view 创建次数（1.0 里通常为 1），和 glowFrames 对比就能看出是不是每帧都在重建
	builds int
	// paused 表示呼吸因为「太久没人动」停了；有人回来时由 resumeBarGlow 恢复
	paused bool

	// 信号在 barView 首次运行时按当前状态创建；窗口建好前只更新上面的普通字段。
	kindSig   *ui.Signal[int]
	labelSig  *ui.Signal[string]
	countSig  *ui.Signal[string]
	widthSig  *ui.Signal[float32]
	appearSig *ui.Signal[float32]
}

var (
	barFont = `Segoe UI Variable Text, Segoe UI, Microsoft YaHei UI`

	barLabelColor = s.Hex("#E8EAED")
	barCountColor = s.Hex("#A9AFB7")
	barDotIdle    = s.Hex("#9AA0A6")
	barDotOn      = s.Hex("#7FC99B")
	barDotErr     = s.Hex("#D4796F")

	barBaseIdle = s.Hex("#2b2f37")
	barBaseOn   = s.Hex("#24382b")
	barWhite    = s.RGBA(255, 255, 255, 1)
	barGreen    = s.RGBA(127, 201, 155, 1)
)

// setBarSignals 在主线程更新胶囊信号。窗口已经建好时走 Window.Update，
// 让写入发生在 mygo 的主线程上下文里；启动阶段（还没有窗口）直接写。
func (a *app) setBarSignals(fn func()) {
	if a.bar != nil {
		a.bar.Update(fn)
		return
	}
	fn()
}

// barKind 把 BarState 的字符串状态换成绘制用的枚举。
func barKind(state string) int {
	switch state {
	case "on":
		return barOn
	case "err":
		return barErr
	}
	return barIdle
}

func barDotColor(kind int) s.Color {
	switch kind {
	case barOn:
		return barDotOn
	case barErr:
		return barDotErr
	}
	return barDotIdle
}

// barStops 把 CSS 的两层合成成一个渐变（底色 + 绿色渐变叠层）。
// 呼吸那一层 rgba(127,201,155,.55)×opacity 不在这里，由 barView 的 Draw
// 每帧画在渐变之上、文字之下——那才能只重绘不重建。
func barStops(kind int) []ui.GradientStop {
	if kind != barOn {
		top := barWhite.Alpha(0.12).Over(barBaseIdle)
		mid := barWhite.Alpha(0.065).Over(barBaseIdle)
		bot := barWhite.Alpha(0.04).Over(barBaseIdle)
		return []ui.GradientStop{{Color: top, At: 0}, {Color: mid, At: 0.46}, {Color: bot, At: 1}}
	}
	layer := func(alpha, at float32) ui.GradientStop {
		return ui.GradientStop{Color: barGreen.Alpha(alpha).Over(barBaseOn), At: at}
	}
	return []ui.GradientStop{layer(0.35, 0), layer(0.22, 0.52), layer(0.16, 1)}
}

// barGlow 返回 0..1 的呼吸相位：余弦，首尾都平缓，没有折点。
func barGlow(p *ui.Painter) float32 {
	period := float64(barBreathPeriod) / float64(time.Second)
	t := float64(p.Now().UnixNano()) / float64(time.Second)
	return float32(0.5 - 0.5*math.Cos(2*math.Pi*t/period))
}

var (
	procGetLastInputInfo = user32.NewProc("GetLastInputInfo")
	procGetTickCount64   = kernel32.NewProc("GetTickCount64")
)

// idleTime 距离上一次键盘/鼠标输入过了多久（屏幕熄灭、没人看的时候靠它停帧）。
func idleTime() time.Duration {
	var li struct {
		Size uint32
		Time uint32
	}
	li.Size = 8
	if r, _, _ := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&li))); r == 0 {
		return 0
	}
	tick, _, _ := procGetTickCount64.Call()
	// 两者都是 32 位毫秒，回绕也成立
	return time.Duration(uint32(tick)-li.Time) * time.Millisecond
}

// barView 建胶囊的常驻视图。窗口底色在叠加模式是透明的（真圆角），
// 嵌入模式才用采样的任务栏底色（子窗口没有逐像素透明）。
//
// 1.0 的视图只运行一次：首帧把当前状态写进信号，之后靠信号更新属性；
// 呼吸叠层由 Draw 每帧只画一个圆角矩形，不重建这棵树。
func (a *app) barView() {
	c := ui.Current()
	a.barUI.builds++

	if a.barUI.kindSig == nil {
		a.barUI.kindSig = ui.NewSignal(a.barUI.kind)
		a.barUI.labelSig = ui.NewSignal(a.statusLabel())
		a.barUI.countSig = ui.NewSignal(leaseCountText(activeCount(a.snap.Leases)))
		a.barUI.widthSig = ui.NewSignal(float32(a.barW - pillInset*2))
		a.barUI.appearSig = ui.NewSignal(a.barUI.appear)
	}

	// 系统「减少动画」：开启时保持静态绿色。Preferences 在 Effect 中会被跟随。
	ui.Effect(func() {
		a.barUI.still = c.Preferences().ReduceMotion
		// still 只在 Draw 里读（Draw 不跟踪信号），偏好变化时补一帧重绘。
		a.invalidate()
	})

	outerStyle := []s.Attr{
		s.Width(s.Fill),
		s.Height(s.Fill),
		s.Align(s.Center),
		s.Justify(s.Center),
	}
	if a.barBG != "" {
		outerStyle = append(outerStyle, s.Background(s.Hex(a.barBG)))
	} else {
		// 真透明：Box 和根节点都要显式透明。根节点默认会画主题背景（深灰
		// #18181b），只改 Box 的话圆角外会留一块浅黑。
		outerStyle = append(outerStyle, s.Background(s.Transparent))
		c.Root().Style(s.Background(s.Transparent))
	}
	outer := ui.Box().Style(outerStyle...)

	// 用「按下」而不是「点击完成」触发：窗口不抢焦点，第一次按下会同时
	// 激活窗口，松开事件可能被系统吃掉——等 Click 的话要点两下才响。
	outer.OnPointer(func(ev ui.PointerEvent) {
		if ev.Kind != ui.PointerPress || ev.Button != 0 {
			return
		}
		a.barUI.clicks++
		dbg("胶囊被按下（第 %d 次）", a.barUI.clicks)
		if mygo.App.IsReady() {
			// 在事件里直接建窗口不安全，排到主线程下一轮
			time.AfterFunc(time.Millisecond, func() { mygo.RunOnMain(a.showPanel) })
		}
	})

	outer.Children(func() {
		pill := ui.Box().Style(
			s.Width(a.barUI.widthSig),
			s.Height(pillHeight),
			s.Radius(pillHeight/2),
			s.Align(s.Center),
			s.Justify(s.Center),
			s.Opacity(a.barUI.appearSig),
			s.Dynamic(func() s.Attr {
				return ui.GradientFill(ui.LinearGradient{
					Angle: 180,
					Stops: barStops(a.barUI.kindSig.Get()),
				})
			}),
		).Draw(a.barGlowFrame)

		pill.Children(func() {
			row := ui.Row().Style(s.Align(s.Center), s.Justify(s.Center), s.Gap(pillGap), s.Padding(0, pillPadX))
			row.Children(func() {
				// NoShrink：文字保持完整宽度，宁可略微溢出也压成省略号
				ui.Text("●").Style(
					s.Font(barFont), s.FontSize(8), s.NoShrink(true), s.SingleLine(true),
					s.TextColor(func() s.Color { return barDotColor(a.barUI.kindSig.Get()) }),
				)
				ui.Text(a.barUI.labelSig).Style(
					s.Font(barFont), s.FontSize(12.5), s.FontWeight(500), s.NoShrink(true), s.SingleLine(true),
					s.TextColor(barLabelColor),
				)
				ui.Text(a.barUI.countSig).Style(
					s.Font(barFont), s.FontSize(12.5), s.NoShrink(true), s.SingleLine(true),
					s.TextColor(barCountColor),
				)
			})
		})
	})
}

// barGlowFrame 画保持中的呼吸叠层（在渐变之上、文字之下）。
// 只画一个半透明绿色圆角矩形，然后用 AnimationFrameRate 只要绘制帧，
// 不重建 view——文字排版不会每帧重来。
func (a *app) barGlowFrame(p *ui.Painter, r ui.Rect) {
	if a.barUI.kind != barOn {
		return
	}
	// 调试：每 100 帧报一次，用来确认绘制帧率（正常应为 ~20fps）
	if a.barUI.glowFrames++; a.barUI.glowFrames%100 == 0 {
		dbg("glow 第 %d 帧，builds=%d appear=%.2f 尺寸 %dx%d",
			a.barUI.glowFrames, a.barUI.builds, a.barUI.appear, a.barW, barHeight)
	}
	glow := float32(0) // 0 = 低位静态绿
	animate := a.cfg.Pulse && !a.barUI.still
	if animate && idleTime() >= barGlowIdle {
		// 没人在看：停掉呼吸帧，保持静态绿（不请求任何绘制帧）
		animate = false
		a.barUI.paused = true
	}
	if animate {
		a.barUI.paused = false
		glow = barGlow(p)
		p.AnimationFrameRate(barGlowFPS)
	}
	alpha := barGlowLow + (barGlowHigh-barGlowLow)*glow
	p.Fill(r, barGreen.Alpha(alpha), pillHeight/2)
}

// resumeBarGlow 呼吸因为「太久没人动」停掉之后，等到有人回来再把它点起来。
// 由 keepOnTop 的 300ms 轮询调用：没有绘制帧的时候只能靠它发现输入。
func (a *app) resumeBarGlow() {
	if !a.barUI.paused || a.bar == nil || !a.cfg.Pulse || a.barUI.still {
		return
	}
	if idleTime() >= barGlowIdle {
		return
	}
	a.barUI.paused = false
	dbg("呼吸恢复（空闲 %v）", idleTime())
	a.invalidate()
}

// updateBarState 刷新胶囊的状态色与文案（主线程）。
// 返回是否发生了变化，调用方据此决定要不要重排宽度。
func (a *app) updateBarState() bool {
	st := Api{a: a}.BarState()
	kind := barKind(st.State)
	sig := st.Label + "|" + st.Count
	if a.barUI.kind == kind && a.barUI.sig == sig {
		return false
	}
	a.barUI.kind, a.barUI.sig = kind, sig
	a.setBarSignals(func() {
		if a.barUI.kindSig != nil {
			a.barUI.kindSig.Set(kind)
		}
		if a.barUI.labelSig != nil {
			a.barUI.labelSig.Set(st.Label)
		}
		if a.barUI.countSig != nil {
			a.barUI.countSig.Set(st.Count)
		}
	})
	a.invalidate()
	return true
}

// showBar 显示胶囊并淡入。任务栏自动隐藏、全屏应用结束、explorer 重启之后
// 胶囊重新出现时，硬切一下有点生硬，改成 ~200ms 的淡入。
// 系统要求减少动画时直接显示。
//
// 点击行为：窗口用 ShowInactive 显示（不抢焦点），所以第一次按下会顺带激活
// 窗口、松开事件可能被系统吃掉；胶囊因此用「按下」而不是 Click 触发。
// 不要给它加 WS_EX_NOACTIVATE —— 实测加上之后鼠标消息完全收不到。
func (a *app) showBar() {
	if a.bar == nil {
		return
	}
	// 已经显示着就别再淡入一次（重新嵌入、重复调用会闪）
	if wasVisible := isWindowVisible(a.bar.NativeHandle()); wasVisible {
		a.bar.ShowInactive()
		a.barUI.appear = 1
		a.setAppearSignal(1)
		a.invalidate()
		return
	}
	a.bar.ShowInactive()
	if a.barUI.still {
		a.barUI.appear = 1
		a.setAppearSignal(1)
		a.invalidate()
		return
	}
	a.barUI.anim++
	token := a.barUI.anim
	a.barUI.appear = 0
	a.setAppearSignal(0)
	a.invalidate()

	go func() {
		const frames = 12 // ~16ms 一帧，约 200ms
		for i := 1; i <= frames; i++ {
			time.Sleep(16 * time.Millisecond)
			k := float32(i) / frames
			eased := 1 - (1-k)*(1-k)*(1-k) // ease-out：起步快、收尾稳
			mygo.RunOnMain(func() {
				if a.bar == nil || a.barUI.anim != token {
					return // 窗口没了，或又出现了一次
				}
				a.barUI.appear = eased
				a.setAppearSignal(eased)
			})
		}
	}()
}

// setAppearSignal 把淡入进度送进 UI 信号；窗口建好前只更新普通字段。
func (a *app) setAppearSignal(v float32) {
	if sig := a.barUI.appearSig; sig != nil {
		a.setBarSignals(func() { sig.Set(v) })
	}
}
