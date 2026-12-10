// 最小接入示例：生成设备密钥 → 注册 → 登录 → 取配置。
//
// 运行前把 baseUrl 换成你的站点地址。
import 'package:cncp_sdk/cncp_sdk.dart';

Future<void> main() async {
  final api = CncpApi(baseUrl: 'https://your-site.example');

  // 1) 生成设备密钥对并注册设备
  final (publicKey, privateKey) = await CncpCrypto.generateDeviceKey();
  final deviceId = 'd_${CncpCrypto.randomHex(16)}';
  await api.registerDevice(
    deviceId: deviceId,
    publicKey: publicKey,
    name: 'example-client',
  );

  // 2) 登录，拿到会话令牌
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
