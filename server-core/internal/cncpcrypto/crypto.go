// Package cncpcrypto 实现 cncp/v1 协议第 1 节规定的密码学流程。
//
// 与 `clash-sub-panel/src/CryptoApi.php` **逐字节等价**。这不是"差不多就行"的地方：
// 任何一处不一致，症状都只是客户端报"配置解密失败"，而在服务端看不到任何异常。
// 所以本包所有常量都标注了它对应的 PHP 原文，且 tests 里用固定向量钉住输出。
//
// 流程（每次 /api/v1/config 请求都完整走一遍）：
//
//  1. 服务端生成一次性 X25519 密钥对 eph
//  2. shared = X25519(eph.private, device.public)                    32 字节
//  3. key    = HKDF-SHA256(ikm=shared, salt=空, info="cncp/v1/config", len=32)
//  4. iv     = 随机 12 字节
//  5. ct,tag = AES-256-GCM(key, iv, plaintext)
//
// 前向保密靠第 1 步：临时私钥用完即弃，历史密文事后拿到设备私钥也解不开。
package cncpcrypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"golang.org/x/crypto/hkdf"
)

const (
	// Protocol 是协议标识，同时出现在 meta.protocol 与 HKDF 的 info 里。
	Protocol = "cncp/v1"

	// HKDFInfoConfig 对应 PHP `CryptoApi::HKDF_INFO_CONFIG`。
	//
	// ⚠️ 这个字符串两侧必须逐字节相同。改一个字符不会报错，
	// 只会让所有客户端解不开配置。协议升级必须走 cncp/v2。
	HKDFInfoConfig = "cncp/v1/config"

	// AlgName 对应响应里的 `alg` 字段。
	AlgName = "x25519-hkdf-sha256-aes256gcm"

	// KeyBytes 是 X25519 密钥与派生密钥的长度。
	KeyBytes = 32
	// IVBytes 是 GCM nonce 长度。
	IVBytes = 12
	// TagBytes 是 GCM 标签长度。
	TagBytes = 16
	// TokenBytes 是会话令牌的随机字节数（产出 64 位 hex）。
	TokenBytes = 32
)

var (
	// ErrPublicKey 表示设备公钥不是合法的 32 字节 base64。
	ErrPublicKey = errors.New("cncpcrypto: 设备公钥格式不正确")
	// ErrKeyAgreement 表示 X25519 协商失败（通常是低阶点或全零共享密钥）。
	ErrKeyAgreement = errors.New("cncpcrypto: 密钥协商失败")
	// ErrSeal 表示内容加密失败。
	ErrSeal = errors.New("cncpcrypto: 内容加密失败")
)

// DecodePublicKey 校验并解码客户端上报的 X25519 公钥。
// 对应 PHP `CryptoApi::decodePublicKey()`：base64（严格）后必须 32 字节。
func DecodePublicKey(encoded string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil || len(key) != KeyBytes {
		return nil, ErrPublicKey
	}

	return key, nil
}

// EncodePublicKey 把 32 字节公钥编成 base64（用于回给客户端或写库）。
func EncodePublicKey(raw []byte) string {
	return base64.StdEncoding.EncodeToString(raw)
}

// PublicKeyID 计算公钥指纹，对应 PHP：
//
//	'k1_' . substr(base64_encode(hash('sha256', $rawPublicKey, true)), 0, 16)
//
// 注意 PHP 用**标准** base64（不是 URL-safe），且取的是 base64 **字符串**的前 16 个字符，
// 不是哈希的前 16 字节。客户端自己算的 keyId 只用于索引，不影响解密。
func PublicKeyID(rawPublicKey []byte) string {
	sum := sha256.Sum256(rawPublicKey)

	return "k1_" + base64.StdEncoding.EncodeToString(sum[:])[:16]
}

// EphemeralKeypair 是一次性密钥对。Private 在用完后应尽快丢弃。
type EphemeralKeypair struct {
	Private []byte
	Public  []byte
}

// GenerateEphemeralKeypair 生成一次性 X25519 密钥对。
//
// 对应 PHP `CryptoApi::generateEphemeralKeypair()`：32 字节随机私钥 + 基点乘。
// crypto/ecdh 的 NewPrivateKey 会做 RFC 7748 要求的位钳制，与
// sodium_crypto_scalarmult_base 的行为一致。
func GenerateEphemeralKeypair() (EphemeralKeypair, error) {
	private := make([]byte, KeyBytes)
	if _, err := io.ReadFull(rand.Reader, private); err != nil {
		return EphemeralKeypair{}, fmt.Errorf("cncpcrypto: 无法生成临时私钥: %w", err)
	}

	key, err := ecdh.X25519().NewPrivateKey(private)
	if err != nil {
		return EphemeralKeypair{}, fmt.Errorf("cncpcrypto: 临时私钥非法: %w", err)
	}

	return EphemeralKeypair{
		Private: private,
		Public:  key.PublicKey().Bytes(),
	}, nil
}

// DeriveContentKey 用「服务端临时私钥 + 设备公钥」派生本次内容的对称密钥。
// 对应 PHP `CryptoApi::deriveContentKey()`。
func DeriveContentKey(ephemeralPrivate, devicePublicKey []byte) ([]byte, error) {
	if len(ephemeralPrivate) != KeyBytes || len(devicePublicKey) != KeyBytes {
		return nil, ErrKeyAgreement
	}

	privateKey, err := ecdh.X25519().NewPrivateKey(ephemeralPrivate)
	if err != nil {
		return nil, fmt.Errorf("%w: 临时私钥非法", ErrKeyAgreement)
	}

	publicKey, err := ecdh.X25519().NewPublicKey(devicePublicKey)
	if err != nil {
		return nil, fmt.Errorf("%w: 设备公钥非法", ErrKeyAgreement)
	}

	shared, err := privateKey.ECDH(publicKey)
	if err != nil {
		// crypto/ecdh 在共享密钥全零时返回错误，对应 sodium 抛 SodiumException。
		// 这是必须拒绝的情况：全零共享密钥意味着对方用了低阶点，
		// 此时派生出的"密钥"是公开可算的。
		return nil, ErrKeyAgreement
	}

	return HKDFSHA256(shared, HKDFInfoConfig, KeyBytes)
}

// HKDFSHA256 对应 PHP `CryptoApi::hkdfSha256()`（HKDF-SHA256, extract+expand）。
//
// PHP 传的 salt 是空字符串。RFC 5869 §2.2 规定「salt 未提供时用 HashLen 个 0 字节」，
// 而 HMAC 会把密钥右侧补 0 到分组长度（SHA-256 是 64 字节），
// 所以**空 salt 与 32 个 0 字节的 salt 结果完全相同**。这里传 nil 即可，
// 不必手动构造 32 个 0 —— 行为一致，且少一处可能写错的地方。
func HKDFSHA256(ikm []byte, info string, length int) ([]byte, error) {
	reader := hkdf.New(sha256.New, ikm, nil, []byte(info))

	key := make([]byte, length)
	if _, err := io.ReadFull(reader, key); err != nil {
		return nil, fmt.Errorf("cncpcrypto: HKDF 派生失败: %w", err)
	}

	return key, nil
}

// Envelope 是下发给客户端的密文信封，字段名与协议响应一一对应。
type Envelope struct {
	EphPub     string
	IV         string
	Tag        string
	Ciphertext string
	KeyIDUsed  string
}

// SealForDevice 加密明文并打包成协议要求的信封字段。
// 对应 PHP `CryptoApi::sealForDevice()`。
func SealForDevice(plaintext string, devicePublicKey []byte) (Envelope, error) {
	if len(devicePublicKey) != KeyBytes {
		return Envelope{}, ErrPublicKey
	}

	ephemeral, err := GenerateEphemeralKeypair()
	if err != nil {
		return Envelope{}, err
	}
	// 函数返回后临时私钥就没有引用了。Go 不保证立刻清零内存，
	// 但私钥不会离开这个栈帧，也不会被写进日志或返回给调用方。
	defer zero(ephemeral.Private)

	key, err := DeriveContentKey(ephemeral.Private, devicePublicKey)
	if err != nil {
		return Envelope{}, err
	}
	defer zero(key)

	block, err := aes.NewCipher(key)
	if err != nil {
		return Envelope{}, fmt.Errorf("%w: %v", ErrSeal, err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return Envelope{}, fmt.Errorf("%w: %v", ErrSeal, err)
	}
	if gcm.NonceSize() != IVBytes || gcm.Overhead() != TagBytes {
		// 标准库保证了这一点，写出来是为了让"GCM 参数变了"这件事立刻暴露，
		// 而不是变成客户端那边一句"解密失败"。
		return Envelope{}, fmt.Errorf("%w: GCM 参数异常 nonce=%d tag=%d", ErrSeal, gcm.NonceSize(), gcm.Overhead())
	}

	iv := make([]byte, IVBytes)
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return Envelope{}, fmt.Errorf("%w: 无法生成 IV: %v", ErrSeal, err)
	}

	sealed := gcm.Seal(nil, iv, []byte(plaintext), nil)
	tag := sealed[len(sealed)-TagBytes:]
	ciphertext := sealed[:len(sealed)-TagBytes]

	return Envelope{
		EphPub:     base64.StdEncoding.EncodeToString(ephemeral.Public),
		IV:         base64.StdEncoding.EncodeToString(iv),
		Tag:        base64.StdEncoding.EncodeToString(tag),
		Ciphertext: base64.StdEncoding.EncodeToString(ciphertext),
		KeyIDUsed:  PublicKeyID(devicePublicKey),
	}, nil
}

// Open 是 SealForDevice 的逆运算，用于**测试**验证服务端产出可被
// 「只持有设备私钥」的一方解开。生产服务端不会调用它（它没有设备私钥）。
func Open(envelope Envelope, devicePrivateKey []byte) (string, error) {
	ephPub, err := base64.StdEncoding.DecodeString(envelope.EphPub)
	if err != nil || len(ephPub) != KeyBytes {
		return "", ErrPublicKey
	}
	iv, err := base64.StdEncoding.DecodeString(envelope.IV)
	if err != nil || len(iv) != IVBytes {
		return "", fmt.Errorf("%w: iv 非法", ErrSeal)
	}
	tag, err := base64.StdEncoding.DecodeString(envelope.Tag)
	if err != nil || len(tag) != TagBytes {
		return "", fmt.Errorf("%w: tag 非法", ErrSeal)
	}
	ciphertext, err := base64.StdEncoding.DecodeString(envelope.Ciphertext)
	if err != nil {
		return "", fmt.Errorf("%w: 密文非法", ErrSeal)
	}

	key, err := DeriveContentKey(devicePrivateKey, ephPub)
	if err != nil {
		return "", err
	}
	defer zero(key)

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrSeal, err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrSeal, err)
	}

	sealed := make([]byte, 0, len(ciphertext)+len(tag))
	sealed = append(sealed, ciphertext...)
	sealed = append(sealed, tag...)

	plaintext, err := gcm.Open(nil, iv, sealed, nil)
	if err != nil {
		return "", fmt.Errorf("%w: GCM 校验失败", ErrSeal)
	}

	return string(plaintext), nil
}

// GenerateDeviceID 生成服务端兜底用的设备 ID，格式 `d_` + 32 位 hex。
//
// 正常路径下 deviceId 由客户端生成，服务端只校验格式。
func GenerateDeviceID() (string, error) {
	raw := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return "", fmt.Errorf("cncpcrypto: 无法生成 deviceId: %w", err)
	}

	return "d_" + hex.EncodeToString(raw), nil
}

// IssueSessionToken 生成会话令牌，返回 [明文, 存储用哈希]。
//
// 对应 PHP `CryptoApi::issueSessionToken()`：明文是 64 位 hex，
// 服务端只存 SHA-256 的 hex。**沿用同一方案**有一个实际好处：
// 迁移时现有会话记录可以直接沿用，已登录的客户端不必重新登录。
func IssueSessionToken() (token string, hash string, err error) {
	raw := make([]byte, TokenBytes)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return "", "", fmt.Errorf("cncpcrypto: 无法生成令牌: %w", err)
	}

	token = hex.EncodeToString(raw)

	return token, HashSessionToken(token), nil
}

// HashSessionToken 对应 PHP `CryptoApi::hashSessionToken()`。
func HashSessionToken(token string) string {
	sum := sha256.Sum256([]byte(token))

	return hex.EncodeToString(sum[:])
}

// ValidDeviceID 校验 deviceId 格式，对应 PHP `ProtocolApi::validateDeviceId()`。
// 见 `ProtocolApi`：必须是 `d_` 前缀 + 32 位小写 hex。
func ValidDeviceID(deviceID string) bool {
	if !strings.HasPrefix(deviceID, "d_") || len(deviceID) != 34 {
		return false
	}

	for _, r := range deviceID[2:] {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}

	return true
}

// zero 尽力清零敏感字节切片。
//
// 诚实说明：Go 的 GC 可能已经复制过这块内存，所以这不是密码学意义上的
// "保证擦除"。它的价值是缩短密钥在堆上的存活窗口，属于纵深防御而非保证。
func zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
