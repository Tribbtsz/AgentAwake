package main

// screen.go — 立即息屏（只关显示，不碰睡眠/休眠设置）
//
// 「不休眠」由守护进程钉住线程的 ES_SYSTEM_REQUIRED 和「睡眠/休眠=从不」负责，
// 这里只负责关显示，两者互不干扰。没有活跃租约时拒绝执行：否则屏幕黑了，
// 系统却可能按原设置睡过去。
//
// 关屏分两段：
//  1. 短超时法优先：临时把当前方案的熄屏超时设为 1 秒，让系统走正常的
//     空闲关屏路径。多屏机器上广播法关屏会闪烁（各屏掉电/重新协商信号
//     不同步），正常空闲关屏平稳得多。关掉后立刻恢复原熄屏超时（恢复
//     设置不会唤醒正在熄屏的显示器，唤醒只认输入）。
//  2. 广播法兜底：短超时法靠「无输入满 1 秒」触发，用户一直动鼠标时
//     永远凑不够空闲时间。等超时窗口耗尽后恢复原值，再用
//     SendMessageTimeout(HWND_BROADCAST, SC_MONITORPOWER, 2) 强制关屏。
//
// 短超时改动先把原值落盘（displayoff.json）：进程在窗口期崩掉也不会
// 卡在 1 秒，下次启动时 healDisplayOffPending 按快照恢复。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	wmSysCommand    = 0x0112
	scMonitorPower  = 0xF170
	monitorPowerOff = 2
	hwndBroadcast   = 0xFFFF
	smtoAbortIfHung = 0x0002

	// displayOffTimeoutSecs 短超时法临时设的熄屏超时（秒）
	displayOffTimeoutSecs = 1
	// displayOffIdleOK 无输入持续多久判定为已关屏：1 秒超时 + 关屏过渡余量。
	// 判定偏保守些：若系统把 1 秒钳到更大的最小值，过早判定成功会在关屏
	// 落定前就恢复原超时，把这次关屏取消掉。
	displayOffIdleOK = 2200 * time.Millisecond
	// displayOffDeadline 短超时法最长等待：用户一直动鼠标时不无限等，
	// 到点恢复原值转广播法兜底。
	displayOffDeadline = 6 * time.Second
)

var procSendMessageTimeoutW = windows.NewLazySystemDLL("user32.dll").NewProc("SendMessageTimeoutW")
var procSetCursorPos = windows.NewLazySystemDLL("user32.dll").NewProc("SetCursorPos")
var procGetSystemPowerStatus = kernel32.NewProc("GetSystemPowerStatus")

// systemPowerStatus 对应 Win32 SYSTEM_POWER_STATUS（只用首字节判断市电/电池）。
type systemPowerStatus struct {
	ACLineStatus        byte // 0=电池 1=市电 255=未知
	BatteryFlag         byte
	BatteryLifePercent  byte
	SystemStatusFlag    byte
	BatteryFullLifetime uint32
	BatteryLifeTime     uint32
}

// turnOffDisplay 向当前桌面广播息屏请求（兜底路径）。
// 用 SendMessageTimeout 而不是 SendMessage：HWND_BROADCAST 会逐个送达所有顶层
// 窗口，碰到无响应的窗口时 SendMessage 会一直卡住；超时就放弃，不拖住调用方。
func turnOffDisplay() error {
	var res uintptr
	r, _, err := procSendMessageTimeoutW.Call(
		hwndBroadcast, wmSysCommand, scMonitorPower, monitorPowerOff,
		smtoAbortIfHung, 3000, uintptr(unsafe.Pointer(&res)),
	)
	if r == 0 {
		if e, ok := err.(windows.Errno); !ok || e != 0 {
			return err
		}
		return fmt.Errorf("系统未响应息屏请求")
	}
	return nil
}

// 距上次键鼠输入的时长复用 barnative.go 的 idleTime()（同一套 LASTINPUTINFO）。

// ---------- 短超时法：快照落盘，崩溃后可恢复 ----------

type displayOffPending struct {
	Scheme string `json:"scheme"`
	AC     int    `json:"ac"`
	DC     int    `json:"dc"`
	At     string `json:"at"`
}

func displayOffPath() string { return filepath.Join(dataDir(), "displayoff.json") }

func saveDisplayOffPending(p *displayOffPending) error {
	ensureDirs()
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(displayOffPath(), append(b, '\n'), 0o644)
}

func loadDisplayOffPending() (*displayOffPending, bool) {
	b, err := os.ReadFile(displayOffPath())
	if err != nil {
		return nil, false
	}
	var p displayOffPending
	if json.Unmarshal(b, &p) != nil {
		return nil, false
	}
	return &p, true
}

func clearDisplayOffPending() { _ = os.Remove(displayOffPath()) }

// restoreDisplayOff 把临时改动的熄屏超时写回快照原值（写回收快照的方案，
// 和睡眠恢复同一套语义：中途换过方案也不能写错对象）。
func restoreDisplayOff(p *displayOffPending) {
	if p.AC >= 0 {
		setPowerValueFor(p.Scheme, displayTarget, true, p.AC)
	}
	if p.DC >= 0 {
		setPowerValueFor(p.Scheme, displayTarget, false, p.DC)
	}
	_, _ = runHidden(powercfgPath(), "/setactive", "SCHEME_CURRENT")
}

// healDisplayOffPending 启动自愈：上次快速息屏在窗口期异常退出、熄屏超时
// 还停在 1 秒时，按落盘快照恢复。守护进程与面板启动、再次息屏前都会调用。
func healDisplayOffPending() {
	p, ok := loadDisplayOffPending()
	if !ok {
		return
	}
	restoreDisplayOff(p)
	clearDisplayOffPending()
	logf("awake", "检测到未完成的快速息屏，已恢复原熄屏超时")
}

// quietOffAttempt 短超时法：把熄屏超时临时设为 1 秒，等空闲关屏生效。
// 成功或失败都恢复原值（defer 兜底），返回 true 表示已确认关屏。
func quietOffAttempt() bool {
	scheme := activeScheme()
	if scheme == "" {
		return false
	}
	vals := readPowerValue(scheme, displayTarget)
	acOK, dcOK := vals.AC >= 0, vals.DC >= 0
	// 必须能改到当前供电方式对应的那一项、且能恢复它：读不到原值的项
	// 若当前在用，短超时法无效（改了也关不了或恢复不了），直接转兜底。
	var ps systemPowerStatus
	r, _, _ := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&ps)))
	if r != 0 {
		switch ps.ACLineStatus {
		case 1: // 市电
			if !acOK {
				return false
			}
		case 0: // 电池
			if !dcOK {
				return false
			}
		default: // 未知：两侧都必须可改可恢复
			if !acOK || !dcOK {
				return false
			}
		}
	} else if !acOK || !dcOK {
		return false
	}

	pending := &displayOffPending{Scheme: scheme, AC: vals.AC, DC: vals.DC, At: stamp(time.Now())}
	if err := saveDisplayOffPending(pending); err != nil {
		return false
	}
	defer func() {
		restoreDisplayOff(pending)
		clearDisplayOffPending()
	}()

	if acOK {
		setPowerValue(displayTarget, true, displayOffTimeoutSecs)
	}
	if dcOK {
		setPowerValue(displayTarget, false, displayOffTimeoutSecs)
	}
	_, _ = runHidden(powercfgPath(), "/setactive", "SCHEME_CURRENT")

	deadline := time.Now().Add(displayOffDeadline)
	for time.Now().Before(deadline) {
		if idleTime() >= displayOffIdleOK {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// cmdScreenOff 立即息屏，前提是租约生效且守护进程已进入保持模式。
func cmdScreenOff(o *options) int {
	now := time.Now()
	active := 0
	for _, l := range loadLeases() {
		if inactiveReason(l, now) == "" {
			active++
		}
	}
	if active == 0 {
		fmt.Fprintln(os.Stderr, "当前没有生效的租约，不执行息屏（避免随后按系统设置休眠）")
		return 1
	}

	// ES_SYSTEM_REQUIRED 是按线程生效的，短命的命令行进程自己声明一下没用；
	// 真正拦住睡眠的是守护进程那个钉住的线程，所以它必须先进入 keep。
	if !supervisorRunning() {
		fmt.Fprintln(os.Stderr, "守护进程未运行，暂不息屏（巡检任务会重新拉起）")
		return 1
	}
	if rt := readRuntime(); rt == nil || rt.Mode != "keep" {
		if !waitHolding(2 * time.Second) {
			fmt.Fprintln(os.Stderr, "守护进程尚未进入保持模式，暂不息屏")
			return 1
		}
	}

	// 上次异常退出可能留下停在 1 秒的熄屏超时，先恢复干净再往下走。
	healDisplayOffPending()

	// 先把光标移到屏幕左上角再息屏：否则光标停在面板按钮上，唤醒后的
	// 第一次点击又会触发息屏；而且息屏后不能再产生任何输入，移动光标
	// 本身可能唤醒显示器造成闪烁（多显示器唤醒握手时尤其明显），顺序不能反。
	procSetCursorPos.Call(0, 0)

	method := "timeout"
	if !quietOffAttempt() {
		// 等待期间用户可能又把光标停回按钮上，兜底前再移一次（移动在息屏
		// 之前完成，息屏后不产生输入）。
		procSetCursorPos.Call(0, 0)
		if err := turnOffDisplay(); err != nil {
			fmt.Fprintln(os.Stderr, "息屏请求失败:", err)
			logf("awake", "立即息屏失败: %v", err)
			return 1
		}
		method = "broadcast"
	}
	logf("awake", "立即息屏（%s，%d 个租约保持中，系统不休眠）", method, active)
	if o.jsonOut {
		printJSON(map[string]any{"ok": true, "activeLeases": active, "method": method})
		return 0
	}
	fmt.Println("已发送息屏请求，系统仍保持不休眠。")
	return 0
}
