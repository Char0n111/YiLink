import 'dart:convert';
import 'dart:math';
import 'dart:typed_data';

import 'package:cryptography/cryptography.dart';

/// cncp/v1 信封加密（与服务端 internal/cncpcrypto 对齐）
///
///   共享密钥 = X25519(设备私钥, 服务端 ephPub)
///   key      = HKDF-SHA256(ikm=共享密钥, salt=空, info="cncp/v1/config", 32B)
///   明文     = AES-256-GCM(密文, iv, tag)
class CncpCrypto {
  static const info = 'cncp/v1/config';

  static final _x25519 = X25519();
  static final _hkdf = Hkdf(hmac: Hmac.sha256(), outputLength: 32);
  static final _aes = AesGcm.with256bits();

  static Uint8List randomBytes(int length) {
    final random = Random.secure();
    return Uint8List.fromList(
      List<int>.generate(length, (_) => random.nextInt(256)),
    );
  }

  /// 小写 hex 随机串（nonce 用）
  static String randomHex(int bytes) => randomBytes(
    bytes,
  ).map((byte) => byte.toRadixString(16).padLeft(2, '0')).join();

  /// 新的设备密钥对：返回 (公钥 base64, 私钥种子 base64)
  static Future<(String, String)> generateDeviceKey() async {
    final keyPair = await _x25519.newKeyPair();
    final publicKey = await keyPair.extractPublicKey();
    final seed = await keyPair.extractPrivateKeyBytes();
    return (base64.encode(publicKey.bytes), base64.encode(seed));
  }

  /// 用私钥种子 + 服务端临时公钥解出配置明文
  static Future<String> decryptConfig({
    required String privateKeyB64,
    required String ephemeralPublicKeyB64,
    required String ivB64,
    required String tagB64,
    required String ciphertextB64,
  }) async {
    final keyPair = await _x25519.newKeyPairFromSeed(
      base64.decode(privateKeyB64),
    );
    final remote = SimplePublicKey(
      base64.decode(ephemeralPublicKeyB64),
      type: KeyPairType.x25519,
    );
    final shared = await _x25519.sharedSecretKey(
      keyPair: keyPair,
      remotePublicKey: remote,
    );
    final sharedBytes = await shared.extractBytes();
    final key = await _hkdf.deriveKey(
      secretKey: SecretKey(sharedBytes),
      nonce: const <int>[],
      info: utf8.encode(info),
    );
    final box = SecretBox(
      base64.decode(ciphertextB64),
      nonce: base64.decode(ivB64),
      mac: Mac(base64.decode(tagB64)),
    );
    final clear = await _aes.decrypt(box, secretKey: key);
    return utf8.decode(clear, allowMalformed: false);
  }
}
