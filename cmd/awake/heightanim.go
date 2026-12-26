package main

import (
	"math"
	"time"

	"github.com/egoist/mygo"
)

// heightanim.go — 面板窗口高度的平滑过渡
//
// 租约增减、更新卡片展开/收起、切换页面都会改变内容高度。以前每次只调一次
// SetSize 直接落到最终高度，窗口和页面一起猛地跳一下。
//
// 关键做法：面板窗口本身固定为最大高度（panelHeightLimit），WebView2 的
// 视口尺寸从头到尾不变，页面布局一次到位；高度变化只改窗口的裁剪区域
// （SetWindowRgn）。逐帧动画只是廉价的区域裁剪，不触发 WebView2 resize、
// 不重排页面、不重绘内容，所以可以稳定跑满 60fps，不会掉帧。
// 区域同时决定命中测试：被裁掉的下方区域点击会穿透到后面的窗口。
//
// 所有状态只在主线程读写，和 app 的其它字段一样；后台 goroutine 只负责定时
// 通过 RunOnMain 提交一帧，并用 animGen 判断自己是否已过期。

const (
	heightAnimDur  = 220 * time.Millisecond
	heightAnimStep = 16 * time.Millisecond
	// panelCornerRadius 窗口微圆角（DIP），与 style.css 的 --win-radius 保持一致
	panelCornerRadius = 6
)

type heightMode int

const (
	// heightAnimate 正常情况：从当前可见高度缓动到目标高度
	heightAnimate heightMode = iota
	// heightImmediate 不动画，但目标高度没变时不动区域（首帧显示）
	heightImmediate
	// heightForce 不动画且强制重设一次（跨 DPI、拖动结束，需要刷新 WebView 缩放）
	heightForce
)

// easeOutCubic 先快后缓，和 CSS 的 --ease 观感接近
func easeOutCubic(t float64) float64 {
	if t <= 0 {
		return 0
	}
	if t >= 1 {
		return 1
	}
	u := 1 - t
	return 1 - u*u*u
}

// scaledPx 与 mygo 内部 scaled(v, dpi, 96) 一致：四舍五入的 DIP→物理像素
func scaledPx(dip, dpi int) int {
	return (2*dip*dpi + 96) / 192
}

// panelDPI 取窗口当前 DPI（拿不到按 96）
func panelDPI(hwnd uintptr) int {
	if d, _, _ := procGetDpiForWindow.Call(hwnd); d != 0 {
		return int(d)
	}
	return 96
}

// setPanelRegion 按物理像素把窗口裁剪到 dipH 高、带微圆角（主线程）。
// 窗口实际尺寸不变，只是可见区域变化；系统接管 rgn 的生命周期。
// CreateRoundRectRgn 的右下角是开区间，宽高各 +1 才得到完整像素尺寸。
func setPanelRegion(hwnd uintptr, dipH int) {
	if hwnd == 0 {
		return
	}
	dpi := panelDPI(hwnd)
	w, h := scaledPx(panelWidth, dpi), scaledPx(dipH, dpi)
	r := scaledPx(panelCornerRadius, dpi)
	if r < 0 {
		r = 0
	}
	rgn, _, _ := procCreateRoundRectRgn.Call(0, 0, uintptr(w+1), uintptr(h+1), uintptr(r*2), uintptr(r*2))
	if rgn == 0 {
		return
	}
	procSetWindowRgn.Call(hwnd, rgn, 1)
}

// panelHeightLimit 当前窗口所在显示器允许的最大高度（DIP）。
// 面板可能被拖到较矮的副屏，统一在这里按工作区收上限，避免底部出屏。
func (a *app) panelHeightLimit() int {
	maxH := panelMaxHeight
	if a.win != nil {
		if wa := windowWorkHeightDip(a.win.NativeHandle()); wa > 0 && wa-8 < maxH {
			maxH = wa - 8
		}
	}
	return maxH
}

// setPanelHeight 把面板可见高度设到 h（主线程调用）。
// 正在往同一个目标走时不重启动画（轮询/多次 FitHeight 会带同一个值来）；
// 目标中途变了则从当前可见高度平滑转向新目标，不会倒退或闪一下。
func (a *app) setPanelHeight(h int, mode heightMode) {
	if a.win == nil || a.panelDragging {
		return
	}
	h = clampInt(h, panelMinHeight, a.panelHeightLimit())
	if a.animActive && a.animTarget == h {
		return
	}
	if !a.animActive && a.animApplied == h && mode != heightForce {
		return
	}
	hwnd := a.win.NativeHandle()
	if mode == heightAnimate && !a.winPending && !mygo.Theme.Preferences().ReduceMotion && a.animApplied > 0 && a.animApplied != h {
		gen := a.animGen + 1
		a.animGen = gen
		a.animActive = true
		a.animTarget = h
		go a.runHeightAnim(gen, a.animApplied, h)
		return
	}
	// 立即落位
	a.animGen++
	a.animActive = false
	a.animTarget = h
	a.animApplied = h
	if mode == heightForce {
		// 跨 DPI / 拖动结束：窗口按当前 DPI 重设到最大高度，强制 WebView2 刷新缩放
		a.win.SetSize(panelWidth, a.panelHeightLimit())
	}
	setPanelRegion(hwnd, h)
}

// cancelHeightAnim 取消正在跑的高度动画（拖动、窗口关闭时调用）
func (a *app) cancelHeightAnim() {
	a.animGen++
	a.animActive = false
	a.animApplied = 0
}

// runHeightAnim 按帧把窗口可见高度推到目标；每帧都回主线程，与拖动循环同一套约定
func (a *app) runHeightAnim(gen uint64, from, to int) {
	start := time.Now()
	ticker := time.NewTicker(heightAnimStep)
	defer ticker.Stop()
	for range ticker.C {
		done := false
		mygo.RunOnMain(func() {
			if a.animGen != gen || !a.animActive || a.win == nil || a.panelDragging {
				return
			}
			hwnd := a.win.NativeHandle()
			t := float64(time.Since(start)) / float64(heightAnimDur)
			if t >= 1 {
				a.animActive = false
				a.animApplied = to
				setPanelRegion(hwnd, to)
				done = true
				return
			}
			h := from + int(math.Round(float64(to-from)*easeOutCubic(t)))
			if h != a.animApplied {
				a.animApplied = h
				setPanelRegion(hwnd, h)
			}
		})
		if done {
			return
		}
	}
}
