package main

// update_install_test.go — 自动更新的校验与解包

import (
	"archive/zip"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

func TestParseChecksum(t *testing.T) {
	text := "abc123  AgentAwake-v0.5.0-windows-x64.zip\ndef456  other.zip\n"
	got, ok := parseChecksum(text, "AgentAwake-v0.5.0-windows-x64.zip")
	if !ok || got != "abc123" {
		t.Errorf("parseChecksum = %q, %v，想要 abc123", got, ok)
	}
	if _, ok := parseChecksum(text, "missing.zip"); ok {
		t.Error("缺失的文件名不应命中")
	}
}

func TestVerifyDigestSignature(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("fake zip bytes"))
	sig := ed25519.Sign(priv, digest[:])

	pubB64 := base64.StdEncoding.EncodeToString(pub)
	sigB64 := base64.StdEncoding.EncodeToString(sig)
	if err := verifyDigestSignature(pubB64, sigB64, digest[:]); err != nil {
		t.Errorf("合法签名应通过：%v", err)
	}

	// 篡改摘要必须被拒
	bad := sha256.Sum256([]byte("tampered"))
	if err := verifyDigestSignature(pubB64, sigB64, bad[:]); err == nil {
		t.Error("篡改后的摘要不应通过验签")
	}
	// 换一把公钥也应被拒
	pub2, _, _ := ed25519.GenerateKey(rand.Reader)
	if err := verifyDigestSignature(base64.StdEncoding.EncodeToString(pub2), sigB64, digest[:]); err == nil {
		t.Error("别的公钥不应通过验签")
	}
}

func TestExtractExe(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "pkg.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("AgentAwake/awake.exe")
	_, _ = w.Write([]byte("MZ fake exe"))
	// 干扰项：同名在别处、以及无关文件
	w, _ = zw.Create("AgentAwake/README.md")
	_, _ = w.Write([]byte("readme"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	dest := filepath.Join(dir, "out.exe")
	if err := extractExe(zipPath, "awake.exe", dest); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(dest)
	if err != nil || string(b) != "MZ fake exe" {
		t.Errorf("解出的内容不对：%q err=%v", b, err)
	}
}
