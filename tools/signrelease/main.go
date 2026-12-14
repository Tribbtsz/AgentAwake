// signrelease 给发布包签名：对 zip 的 SHA-256 摘要做 Ed25519 签名，
// 输出 base64 签名文件 update.sig，程序里用内置公钥验。
//
// 私钥来源（二选一）：
//   - 环境变量 AGENTAWAKE_UPDATE_PRIVATE_KEY（CI Secret，base64）
//   - -keyfile 指向的本地私钥文件（开发机用）
//
// 私钥格式：64 字节 Ed25519 私钥的 base64；32 字节种子也可以，程序会展开。
// 公钥只用来核对写没写错：-pubonly 时打印内置公钥应有值。
package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

func main() {
	in := flag.String("in", "", "要签名的 zip 路径")
	out := flag.String("out", "update.sig", "签名输出路径（base64 文本）")
	keyfile := flag.String("keyfile", "", "私钥文件路径")
	pubonly := flag.Bool("pubonly", false, "只打印公钥（base64）后退出")
	flag.Parse()

	key, err := loadKey(*keyfile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "读取私钥失败:", err)
		os.Exit(1)
	}
	if *pubonly {
		fmt.Println(base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey)))
		return
	}
	if *in == "" {
		fmt.Fprintln(os.Stderr, "缺少 -in")
		os.Exit(1)
	}
	f, err := os.Open(*in)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	sig := ed25519.Sign(key, h.Sum(nil))
	if err := os.WriteFile(*out, []byte(base64.StdEncoding.EncodeToString(sig)+"\n"), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("signed:", *out)
}

func loadKey(path string) (ed25519.PrivateKey, error) {
	var raw []byte
	var err error
	if path != "" {
		raw, err = os.ReadFile(path)
		if err != nil {
			return nil, err
		}
	} else if v := strings.TrimSpace(os.Getenv("AGENTAWAKE_UPDATE_PRIVATE_KEY")); v != "" {
		raw = []byte(v)
	} else {
		return nil, fmt.Errorf("没有私钥：设置环境变量 AGENTAWAKE_UPDATE_PRIVATE_KEY 或用 -keyfile")
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, err
	}
	switch len(b) {
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(b), nil
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(b), nil
	default:
		return nil, fmt.Errorf("私钥长度不对：得到 %d 字节，想要 %d 或 %d", len(b), ed25519.PrivateKeySize, ed25519.SeedSize)
	}
}
