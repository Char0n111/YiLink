// Minimal integration example: generate device keys → register → sign in → fetch config.
//
// Replace baseUrl with your site address before running.
import 'package:cncp_sdk/cncp_sdk.dart';

Future<void> main() async {
  final api = CncpApi(baseUrl: 'https://your-site.example');

  // 1) Generate a device keypair and register the device
  final (publicKey, privateKey) = await CncpCrypto.generateDeviceKey();
  final deviceId = 'd_${CncpCrypto.randomHex(16)}';
  await api.registerDevice(
    deviceId: deviceId,
    publicKey: publicKey,
    name: 'example-client',
  );

  // 2) Sign in and obtain the session token
  final login = await api.login(
    email: 'you@example.com',
    password: 'your-password',
    deviceId: deviceId,
  );
  api.token = login.token;

  // 3) 取配置：内部用设备私钥解密服务端下发的加密信封，
  //    返回可直接交给内核的 Clash / sing-box 配置明文。
  final config = await api.fetchConfig(
    deviceId: deviceId,
    planId: 'your-plan-id',
    privateKey: privateKey,
  );
  print('格式 ${config.format}，节点数 ${config.nodeCount}，'
      '配置长度 ${config.content.length} 字符');
}
