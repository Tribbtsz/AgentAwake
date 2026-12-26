package main

import (
	"testing"
)

func TestEaseOutCubic(t *testing.T) {
	if got := easeOutCubic(-0.5); got != 0 {
		t.Errorf("负数时间应为 0，得到 %v", got)
	}
	if got := easeOutCubic(1.5); got != 1 {
		t.Errorf("超过时长应为 1，得到 %v", got)
	}
	if got := easeOutCubic(0); got != 0 {
		t.Errorf("起点应为 0，得到 %v", got)
	}
	if got := easeOutCubic(1); got != 1 {
		t.Errorf("终点应为 1，得到 %v", got)
	}
	// 先快后缓：前半段走完大部分路程
	if got := easeOutCubic(0.5); got < 0.85 || got > 0.9 {
		t.Errorf("中点应约 0.875，得到 %v", got)
	}
	prev := 0.0
	for i := 1; i <= 20; i++ {
		cur := easeOutCubic(float64(i) / 20)
		if cur < prev {
			t.Errorf("缓动曲线应单调不减：%v < %v", cur, prev)
		}
		prev = cur
	}
}

func TestHeightLimitWithoutWindow(t *testing.T) {
	a := newTestApp()
	if got := a.panelHeightLimit(); got != panelMaxHeight {
		t.Errorf("无窗口时上限应为 %d，得到 %d", panelMaxHeight, got)
	}
	// 窗口还没建好时调用设高不应启动动画或写脏状态
	a.setPanelHeight(500, heightAnimate)
	if a.animActive || a.animApplied != 0 {
		t.Errorf("无窗口时不应启动高度动画")
	}
}

func TestCancelHeightAnim(t *testing.T) {
	a := newTestApp()
	a.animGen = 7
	a.animActive = true
	a.animTarget = 600
	a.animApplied = 480
	a.cancelHeightAnim()
	if a.animGen != 8 || a.animActive || a.animApplied != 0 {
		t.Errorf("取消动画后应自增代次并清空状态，得到 %+v", a)
	}
}
