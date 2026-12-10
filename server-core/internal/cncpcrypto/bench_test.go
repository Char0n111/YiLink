package cncpcrypto

import (
	"crypto/ecdh"
	"crypto/rand"
	"strings"
	"testing"
)

// BenchmarkSealOpenConfig 量一次「配置信封」的加密 + 解密开销。
//
// ===========================================================================
// 这个基准为什么值得留着
// ===========================================================================
// 线上公告里曾经写过一句「为什么连接慢：采用了 X25519 + HKDF + AES-256-GCM，
// 解密需要时间」。这句话是**错的**，而且错得误导人 ——
// 它把用户引向"换个弱一点的加密算法"，而那既不会让连接变快，
// 又会把整个「用户看不到配置」的前提拆掉。
//
// 真实的数量级（本机实测，50 KB 配置）：
//
//	加密 ~几十微秒，解密 ~几十微秒
//
// 而同一条链路上光是「服务端去上游取一次订阅」就要 **1.2 秒**
// （DNS 241ms + 连接 188ms + TLS 452ms，还是复用连接之前的值）。
// 两者差了四个数量级。
//
// 所以留着这个基准：下次再有人觉得"是加密拖慢了连接"，
// `go test -bench=SealOpen ./internal/cncpcrypto/` 一跑就有答案，
// 不用再靠猜。
func BenchmarkSealOpenConfig(b *testing.B) {
	// 一份接近真实大小的配置（线上实测上游订阅约 48 KB）
	plaintext := strings.Repeat("proxies:\n  - name: 节点\n    type: hysteria2\n", 1200)
	b.SetBytes(int64(len(plaintext)))

	deviceKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		envelope, err := SealForDevice(plaintext, deviceKey.PublicKey().Bytes())
		if err != nil {
			b.Fatal(err)
		}

		opened, err := Open(envelope, deviceKey.Bytes())
		if err != nil {
			b.Fatal(err)
		}
		if opened != plaintext {
			b.Fatal("解开的内容与原文不一致")
		}
	}
}
