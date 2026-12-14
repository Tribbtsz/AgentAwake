package main

// update_install.go — 自动更新的「替换」阶段
//
// 检查（update.go）只回答「有没有新版」；这里负责把新版装上：
//   1. 重新拉一次最新 Release，找到 windows-x64 的 zip 与校验/签名附件
//   2. 下载 zip，按发布里的 SHA256 核对完整性；内置了公钥就再验 Ed25519 签名
//      （签名对象是 zip 的 SHA-256 摘要，CI 用 tools/signrelease 生成）
//   3. 解出里面的 awake.exe，写替换脚本后启动它，自己退出
//   4. 脚本等本.pid 退出 → 旧 exe 改名留底 → 新 exe 就位 → 拉起新版探活
//      活不过来就把旧版换回去再拉起，失败不把用户卡在半截上
//
// 为什么用脚本而不是进程内直接换：Windows 不允许覆盖正在运行的 exe，
// 必须等进程退完。新版活检由脚本做，面板只管下载与校验。
// 守护进程（supervisor）是同一 exe 的脱离子进程，替换时它仍在旧映像里跑，
// 租约文件不动；旧守护进程退出后，自然会被新版进程接管。

import (
	"archive/zip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/egoist/mygo"
)

// installUpdate 走完下载路线。dryRun 只下载+校验+解包，不替换、不退出。
func installUpdate(a *app, dryRun bool) error {
	u := up
	u.mu.Lock()
	if u.installing && !dryRun {
		u.mu.Unlock()
		return errors.New("更新正在进行中")
	}
	u.installing = true
	u.installErr = ""
	u.progress = 5
	u.stage = "正在查找新版本…"
	u.mu.Unlock()

	finish := func(oldErr error) error {
		if oldErr != nil {
			u.mu.Lock()
			u.installing = false
			u.progress = 0
			u.stage = ""
			u.installErr = oldErr.Error()
			u.mu.Unlock()
			wlog := "自动更新失败: " + oldErr.Error()
			logf("panel", "%s", wlog)
		}
		return oldErr
	}
	setStage := func(p int, s string) {
		u.mu.Lock()
		u.progress = p
		u.stage = s
		u.mu.Unlock()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	setStage(8, "正在查找新版本…")
	rel, err := fetchLatestRelease(ctx)
	if err != nil {
		return finish(fmt.Errorf("查找新版本失败: %w", err))
	}
	if cmpVersion(rel.TagName, version) <= 0 {
		return finish(errors.New("已是最新版本"))
	}
	zipAsset := findAsset(rel, func(n string) bool { return strings.HasSuffix(n, "-windows-x64.zip") })
	if zipAsset == nil {
		return finish(errors.New("这个版本没有 windows-x64 下载包"))
	}
	sumAsset := findAsset(rel, func(n string) bool { return n == "checksums-sha256.txt" })
	sigAsset := findAsset(rel, func(n string) bool { return n == "update.sig" })

	work, err := os.MkdirTemp("", "awake-update-*")
	if err != nil {
		return finish(err)
	}
	keepWork := false
	defer func() {
		if !keepWork {
			os.RemoveAll(work)
		}
	}()

	zipPath := filepath.Join(work, zipAsset.Name)
	setStage(12, "正在下载更新…")
	if err := downloadFile(ctx, zipAsset.URL, zipPath, func(p int) {
		// 下载进度占前 85%，后面校验/替换是瞬间的事。
		// 阶段文案里不要再带 %：前端只拼一次总进度，不然会出现「10% 19%」两个数。
		setStage(12+p*73/100, "正在下载更新…")
	}); err != nil {
		return finish(fmt.Errorf("下载失败: %w", err))
	}

	setStage(88, "正在校验完整性…")
	digest, err := fileSHA256(zipPath)
	if err != nil {
		return finish(err)
	}
	if sumAsset != nil {
		body, err := fetchBytes(ctx, sumAsset.URL)
		if err != nil {
			return finish(fmt.Errorf("下载校验文件失败: %w", err))
		}
		want, ok := parseChecksum(string(body), zipAsset.Name)
		if !ok {
			return finish(errors.New("校验文件里找不到这个包"))
		}
		if !strings.EqualFold(want, hex.EncodeToString(digest)) {
			return finish(errors.New("下载的文件损坏了（SHA-256 对不上），已放弃替换"))
		}
	} else {
		logf("panel", "发布里没有 checksums-sha256.txt，仅靠签名校验")
	}

	if strings.TrimSpace(updatePubKey) != "" {
		if sigAsset == nil {
			return finish(errors.New("发布缺少签名文件 update.sig，已拒绝替换"))
		}
		setStage(92, "正在验签名…")
		body, err := fetchBytes(ctx, sigAsset.URL)
		if err != nil {
			return finish(fmt.Errorf("下载签名失败: %w", err))
		}
		if err := verifyDigestSignature(updatePubKey, string(body), digest); err != nil {
			return finish(fmt.Errorf("签名校验失败，已拒绝替换: %w", err))
		}
	} else {
		logf("panel", "未内置更新公钥，只按 SHA-256 校验")
	}

	setStage(95, "正在准备新版本…")
	newExe := filepath.Join(work, "awake-new.exe")
	if err := extractExe(zipPath, "awake.exe", newExe); err != nil {
		return finish(fmt.Errorf("解压失败: %w", err))
	}
	if dryRun {
		setStage(100, "校验通过（演练模式，未替换）")
		u.mu.Lock()
		u.installing = false
		u.mu.Unlock()
		return nil
	}

	// 先测安装目录能不能写：不能写就别走到替换那一步。
	target := exePath()
	if !dirWritable(filepath.Dir(target)) {
		return finish(fmt.Errorf("程序所在目录不可写，无法就地更新，请把文件夹移到有写权限的位置后重试"))
	}

	scriptPath := filepath.Join(work, "replace.ps1")
	script := replaceScript(target, newExe, filepath.Join(work, "awake-prev.exe"), work)
	if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
		return finish(err)
	}

	setStage(100, "正在安装，马上重启…")
	cmd := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", scriptPath,
		fmt.Sprint(os.Getpid()), target, newExe, filepath.Join(work, "awake-prev.exe"), work)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	if err := cmd.Start(); err != nil {
		return finish(fmt.Errorf("启动替换程序失败: %w", err))
	}
	// 替换脚本接手后，新文件和脚本都要留在盘上，等它自己清理。
	keepWork = true
	logf("panel", "开始安装更新 %s", rel.TagName)

	if a != nil {
		a.update(func() {
			a.rememberPanelPos()
			mygo.App.Exit(0)
		})
	}
	return nil
}

func findAsset(rel *ghRelease, match func(string) bool) *ghAsset {
	for i := range rel.Assets {
		if match(rel.Assets[i].Name) {
			return &rel.Assets[i]
		}
	}
	return nil
}

// downloadFile 下载到 dest，progress 回调给百分比（0-100）。
func downloadFile(ctx context.Context, url, dest string, progress func(int)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "AgentAwake-updater")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("下载返回 %s", resp.Status)
	}
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer f.Close()
	total := resp.ContentLength
	var done int64
	last := time.Now()
	_, err = io.Copy(f, &progressReader2{r: resp.Body, fn: func(n int64) {
		done += n
		if total > 0 && (time.Since(last) > 150*time.Millisecond || done >= total) {
			last = time.Now()
			if progress != nil {
				progress(int(done * 100 / total))
			}
		}
	}})
	if err != nil {
		return err
	}
	if total > 0 {
		if progress != nil {
			progress(100)
		}
	}
	return f.Close()
}

type progressReader2 struct {
	r  io.Reader
	fn func(int64)
}

func (p *progressReader2) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 && p.fn != nil {
		p.fn(int64(n))
	}
	return n, err
}

func fetchBytes(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "AgentAwake-updater")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("返回 %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

func fileSHA256(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

// parseChecksum 在 checksums 文件里找某个文件名的那一行。
func parseChecksum(text, name string) (string, bool) {
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) >= 2 && fields[1] == name {
			return fields[0], true
		}
	}
	return "", false
}

// verifyDigestSignature 验 Ed25519 签名：签的对象是摘要的 32 个字节，
// 与 tools/signrelease 保持一致。
func verifyDigestSignature(pubB64, sigText string, digest []byte) error {
	pub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pubB64))
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("内置公钥不可用")
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sigText))
	if err != nil {
		return errors.New("签名文件不是有效的 base64")
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), digest, sig) {
		return errors.New("签名对不上")
	}
	return nil
}

// extractExe 从 zip 里取出指定基名的第一个文件。
func extractExe(zipPath, base, dest string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	var pick *zip.File
	for _, f := range zr.File {
		if filepath.Base(f.Name) == base {
			if pick == nil || len(f.Name) < len(pick.Name) {
				pick = f
			}
		}
	}
	if pick == nil {
		return fmt.Errorf("包里没有 %s", base)
	}
	rc, err := pick.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, rc); err != nil {
		return err
	}
	return out.Close()
}

func dirWritable(dir string) bool {
	f, err := os.CreateTemp(dir, ".awake-write-probe-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

// replaceScript 生成替换脚本：等面板退出 → 换文件 → 拉起新版探活 → 活不了就回滚。
func replaceScript(target, newExe, prevExe, work string) string {
	// PowerShell 单引号字符串里 '' 转义单引号；路径来自 os.Executable()，不要拼进命令串。
	q := func(s string) string {
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
	script := `
$waitPid = [int]$args[0]
$old = ` + q(target) + `
$new = ` + q(newExe) + `
$prev = ` + q(prevExe) + `
$work = ` + q(work) + `
# 等面板进程真正退出（文件还被占用时换不动）
while (Get-Process -Id $waitPid -ErrorAction SilentlyContinue) { Start-Sleep -Milliseconds 100 }
Start-Sleep -Milliseconds 400
try {
  if (Test-Path -LiteralPath $prev) { Remove-Item -LiteralPath $prev -Force }
  Move-Item -LiteralPath $old -Destination $prev -Force
  Move-Item -LiteralPath $new -Destination $old -Force
} catch {
  try { if ((Test-Path -LiteralPath $prev) -and -not (Test-Path -LiteralPath $old)) { Move-Item -LiteralPath $prev -Destination $old -Force } } catch {}
  exit 1
}
# 拉起新版并探活：新增的进程 3 秒内要有活着的（面板会再拉一个 _tray 子进程）
$before = @(Get-Process -ErrorAction SilentlyContinue | ForEach-Object { $_.Id })
[void](Start-Process -FilePath $old -ArgumentList 'panel' -PassThru)
Start-Sleep -Seconds 3
$alive = $false
foreach ($pr in Get-Process -ErrorAction SilentlyContinue) {
  if ($before -notcontains $pr.Id) { $alive = $true; break }
}
if (-not $alive) {
  # 新版没起来：杀掉残留、换回旧版、再拉起
  Get-Process -ErrorAction SilentlyContinue | Where-Object { try { $_.Path -eq $old } catch { $false } } | Stop-Process -Force -ErrorAction SilentlyContinue
  Remove-Item -LiteralPath $old -Force -ErrorAction SilentlyContinue
  Move-Item -LiteralPath $prev -Destination $old -Force
  [void](Start-Process -FilePath $old -ArgumentList 'panel')
  exit 2
}
# 活检通过：旧版留底可以删了，临时目录一起清掉
Remove-Item -LiteralPath $prev -Force -ErrorAction SilentlyContinue
Remove-Item -LiteralPath $work -Recurse -Force -ErrorAction SilentlyContinue
exit 0
`
	return script
}
