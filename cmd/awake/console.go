package main

// console.go — 合并成一个 exe 需要的两件小事
//
// 1. detachConsole：托盘模式启动时释放控制台。程序是控制台子系统（这样
//    PowerShell 在终端里裸调用时会等待、能收到输出与退出码），双击打开时
//    系统会给它一个控制台窗口；进托盘之前 FreeConsole 掉，黑窗立刻消失。
//
// 2. dispatch：面板在进程内执行一条命令。原来的 cmd* 都直接写 os.Stdout 并
//    返回退出码，这里把标准输出临时接到临时文件上收集回来，退出码单独处理，
//    面板拿到的结果与以前拉起子进程时一致。

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

var (
	kernel32Con          = windows.NewLazySystemDLL("kernel32.dll")
	procFreeConsole      = kernel32Con.NewProc("FreeConsole")
	procGetConsoleWindow = kernel32Con.NewProc("GetConsoleWindow")
)

// detachConsole 释放当前进程的控制台。
//
// 只有控制台进程才有可释放的控制台。命令行模式下不要调用它——
// 释放之后 stdout/stderr 都会失效，agent 就收不到输出了。
func detachConsole() {
	procFreeConsole.Call()
}

// relaunchDetached 以脱离方式重启自身并立即返回，让调用方的终端拿回提示符。
//
// 托盘是常驻进程，从终端里直接跑会把那个终端占住；脱离之后外壳能马上返回，
// 面板照样弹出来。第二次启动会撞上单实例锁，把「打开面板」转交给已经在跑的
// 那份，所以重复调用 `awake panel` 的行为变成「把面板叫到前台」。
func relaunchDetached(args ...string) {
	if err := exeCommand(append([]string{"_tray"}, args...)...).Start(); err != nil {
		logf("panel", "托盘启动失败: %v", err)
	}
}

// trayArgs 把 o.trayFlag 还原成命令行开关（parseArgs 已剥掉前导横线）。
func trayArgs(flags []string) []string {
	out := make([]string, 0, len(flags))
	for _, f := range flags {
		out = append(out, "--"+f)
	}
	return out
}

// hasConsole 报告当前进程是否挂在某个控制台上（双击 / 终端里都会是 true）。
// 目前只用于调试输出，保留是因为排查「双击时黑窗有没有消失」时它最直接。
func hasConsole() bool {
	h, _, _ := procGetConsoleWindow.Call()
	return h != 0
}

// ---------- 进程内命令调用 ----------

// dispatch 在当前进程里执行一条命令并返回它写到 stdout+stderr 的内容。
//
// 实现方式：把 os.Stdout / os.Stderr 临时换成临时文件，执行完再换回来读内容。
// 用临时文件而不是管道，是因为 cmd* 里有直接的 fmt.Printf，同步写文件不会有
// 读者/写者缓冲区死锁；面板动作本身很快，几 KB 的开销可以忽略。
func dispatch(args []string) (string, error) {
	o, pos, err := parseArgs(args)
	if err != nil {
		return "参数错误: " + err.Error(), err
	}
	if len(pos) == 0 {
		return "", errors.New("命令无效")
	}
	cmd := strings.ToLower(pos[0])

	// 不跟面板共享进程的命令要拒绝：supervisor 要独占一个线程钉住电源，
	// 托盘模式不能在这里重入。
	switch cmd {
	case "supervisor", "panel", "tray", "trayapp", "_probe", "help":
		return "", errors.New("该命令不能在面板进程内执行: " + cmd)
	}

	f, err := os.CreateTemp("", "awake-cmd-*.log")
	if err != nil {
		return "", err
	}
	path := f.Name()
	defer os.Remove(path)

	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = f, f
	code := runCommand(o, cmd, pos)
	os.Stdout, os.Stderr = oldOut, oldErr
	if err := f.Close(); err != nil {
		return "", err
	}

	b, _ := os.ReadFile(path)
	out := string(b)
	if code != 0 {
		msg := strings.TrimSpace(out)
		if msg == "" {
			msg = fmt.Sprintf("命令失败（退出码 %d）", code)
		}
		return out, errors.New(msg)
	}
	return out, nil
}

// runCommand 与 main() 的后半段同构：返回退出码而不是直接退出进程。
func runCommand(o *options, cmd string, pos []string) int {
	switch cmd {
	case "acquire", "lease", "hold":
		return cmdAcquire(o, cmd)
	case "release", "done", "finish":
		return cmdRelease(o)
	case "extend", "shorten":
		return cmdExtend(o)
	case "heartbeat":
		return cmdHeartbeat(o)
	case "screenoff", "displayoff":
		return cmdScreenOff(o)
	case "stop":
		return cmdStop()
	case "status", "list":
		return cmdStatus(o)
	case "history":
		return cmdHistory(o)
	case "version", "-v", "--version":
		fmt.Println("awake " + version)
		return 0
	}
	fmt.Printf("未知命令: %s\n", cmd)
	return 2
}
