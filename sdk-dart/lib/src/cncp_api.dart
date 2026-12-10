import 'dart:convert';
import 'dart:io';

import 'package:dio/dio.dart';

import 'cncp_crypto.dart';
import 'cncp_meta.dart';

class CncpException implements Exception {
  CncpException(this.code, this.message);

  final String code;
  final String message;

  @override
  String toString() => message;
}

class CncpDevice {
  const CncpDevice({required this.deviceId, required this.status, this.name = ''});

  final String deviceId;
  final String status;
  final String name;
}

class CncpPlanGrant {
  const CncpPlanGrant({
    required this.id,
    required this.title,
    required this.planName,
    required this.remainingDays,
    required this.trafficLimitBytes,
    required this.usedBytes,
    required this.remainingBytes,
    required this.deviceLimit,
    required this.activeDevices,
    required this.canConnect,
    required this.denyReason,
    required this.expiresAt,
  });

  final String id;
  final String title;
  final String planName;
  final int? remainingDays;
  final int trafficLimitBytes;
  final int? usedBytes;
  final int? remainingBytes;
  final int deviceLimit;
  final int activeDevices;
  final bool canConnect;
  final String? denyReason;
  final String expiresAt;

  double? get usedPercent {
    if (trafficLimitBytes <= 0) return null;
    final used = usedBytes;
    if (used == null) return null;
    return (used / trafficLimitBytes).clamp(0.0, 1.0);
  }

  factory CncpPlanGrant.fromJson(Map<String, dynamic> json) => CncpPlanGrant(
    id: '${json['id'] ?? ''}',
    title: '${json['title'] ?? ''}',
    planName: '${json['planName'] ?? ''}',
    remainingDays: json['remainingDays'] as int?,
    trafficLimitBytes: (json['trafficLimitBytes'] as num?)?.toInt() ?? 0,
    usedBytes: (json['usedBytes'] as num?)?.toInt(),
    remainingBytes: (json['remainingBytes'] as num?)?.toInt(),
    deviceLimit: (json['deviceLimit'] as num?)?.toInt() ?? 0,
    activeDevices: (json['activeDevices'] as num?)?.toInt() ?? 0,
    canConnect: json['canConnect'] == true,
    denyReason: json['denyReason'] as String?,
    expiresAt: '${json['expiresAt'] ?? ''}',
  );
}

class CncpPlanOffer {
  const CncpPlanOffer({
    required this.id,
    required this.title,
    required this.durationDays,
    required this.deviceLimit,
    required this.trafficLimitBytes,
    required this.priceCents,
  });

  final int id;
  final String title;
  final int durationDays;
  final int deviceLimit;
  final int trafficLimitBytes;
  final int priceCents;

  factory CncpPlanOffer.fromJson(Map<String, dynamic> json) => CncpPlanOffer(
    id: (json['id'] as num?)?.toInt() ?? 0,
    title: '${json['title'] ?? json['name'] ?? ''}',
    durationDays: (json['durationDays'] as num?)?.toInt() ?? 0,
    deviceLimit: (json['deviceLimit'] as num?)?.toInt() ?? 0,
    trafficLimitBytes: (json['trafficLimitBytes'] as num?)?.toInt() ?? 0,
    priceCents: (json['priceCents'] as num?)?.toInt() ?? 0,
  );
}

class CncpAccount {
  const CncpAccount({
    required this.email,
    required this.qq,
    required this.status,
    required this.plans,
    required this.logPersist,
  });

  final String email;
  final String qq;
  final String status;
  final List<CncpPlanGrant> plans;

  /// 服务端是否允许本机把诊断日志落盘（accounts.log_enabled）。
  final bool logPersist;

  CncpPlanGrant? get current => plans.isEmpty ? null : plans.first;

  factory CncpAccount.fromJson(Map<String, dynamic> json) => CncpAccount(
    email: '${json['email'] ?? ''}',
    qq: '${json['qq'] ?? ''}',
    status: '${json['status'] ?? ''}',
    logPersist: json['logPersist'] == true,
    plans: ((json['plans'] as List?) ?? const [])
        .whereType<Map>()
        .map((item) => CncpPlanGrant.fromJson(item.cast<String, dynamic>()))
        .toList(),
  );
}

class CncpLoginResult {
  const CncpLoginResult({
    required this.token,
    required this.expiresAt,
    required this.account,
    required this.device,
    required this.serverTime,
  });

  final String token;
  final int expiresAt;
  final CncpAccount account;
  final CncpDevice device;
  final int serverTime;
}

class CncpConfigResult {
  const CncpConfigResult({
    required this.content,
    required this.format,
    required this.nodeCount,
    required this.appliedNode,
    required this.appliedMode,
    required this.issuedAt,
    required this.expiresAt,
  });

  final String content;
  final String format;
  final int nodeCount;
  final String appliedNode;
  final String appliedMode;
  final int issuedAt;
  final int expiresAt;
}

/// cncp/v1 客户端（端点契约见服务端 /docs/api）
class CncpApi {
  CncpApi({required this.baseUrl, Dio? dio})
    : _dio = dio ?? Dio() {
    _dio.options = BaseOptions(
      baseUrl: baseUrl,
      connectTimeout: const Duration(seconds: 15),
      receiveTimeout: const Duration(seconds: 30),
      sendTimeout: const Duration(seconds: 15),
      headers: {
        'User-Agent': 'YiLink-Android/${_clientVersion}',
        'Accept': 'application/json',
      },
      responseType: ResponseType.json,
      validateStatus: (status) => status != null && status < 500,
    );
  }

  static const _clientVersion = '2.1.1';

  final String baseUrl;
  final Dio _dio;

  String? token;

  /// 服务端与本机的时间差（秒），用于 /config 的 ts 校验
  int clockOffset = 0;

  int get now => DateTime.now().millisecondsSinceEpoch ~/ 1000 + clockOffset;

  Future<dynamic> _request(
    String method,
    String path, {
    Map<String, dynamic>? body,
    bool auth = false,
  }) async {
    Response<dynamic> response;
    try {
      response = await _dio.request<dynamic>(
        path,
        data: body,
        options: Options(
          method: method,
          headers: {
            if (auth && token != null) 'Authorization': 'Bearer $token',
          },
        ),
      );
    } on DioException catch (error) {
      throw CncpException('network_error', _networkMessage(error));
    }
    final data = response.data;
    if (data is! Map) {
      throw CncpException('bad_response', '服务器返回了无法识别的响应。');
    }
    if (data['ok'] == true) {
      return data['data'];
    }
    final error = data['error'];
    if (error is Map) {
      throw CncpException(
        '${error['code'] ?? 'internal_error'}',
        '${error['message'] ?? '服务器返回了错误。'}',
      );
    }
    throw CncpException('internal_error', '服务器返回了错误。');
  }

  String _networkMessage(DioException error) {
    final type = error.type;
    if (type == DioExceptionType.connectionTimeout ||
        type == DioExceptionType.receiveTimeout ||
        type == DioExceptionType.sendTimeout) {
      return '连接超时，请检查网络后重试。';
    }
    if (error.error is SocketException) {
      return '无法连接服务器，请检查网络。';
    }
    return '网络请求失败，请稍后重试。';
  }

  Future<CncpMeta> meta() async {
    final data = await _request('GET', '/api/v1/meta');
    return CncpMeta.fromJson((data as Map).cast<String, dynamic>());
  }

  Future<CncpStats> stats() async {
    final data = await _request('GET', '/api/v1/stats');
    return CncpStats.fromJson((data as Map).cast<String, dynamic>());
  }

  /// 连接密码校验：功能未开启时服务端恒成功，客户端可以无脑调用。
  Future<void> verifyConnectPassword(String password) async {
    await _request(
      'POST',
      '/api/v1/connect-password/verify',
      auth: true,
      body: {'password': password},
    );
  }

  /// 错误自动上报。服务端回 202，失败也不应打断业务流程。
  Future<void> reportError({
    required String stage,
    required String message,
  }) async {
    await _request(
      'POST',
      '/api/v1/report',
      auth: true,
      body: {
        'platform': Platform.operatingSystem,
        'clientVersion': _clientVersion,
        'stage': stage,
        'message': message,
      },
    );
  }

  Future<List<CncpPlanOffer>> plans() async {
    final data = await _request('GET', '/api/v1/plans');
    final list = (data as Map)['plans'] as List? ?? const [];
    return list
        .whereType<Map>()
        .map((item) => CncpPlanOffer.fromJson(item.cast<String, dynamic>()))
        .toList();
  }

  Future<CncpDevice> registerDevice({
    required String deviceId,
    required String publicKey,
    required String name,
  }) async {
    final data = await _request(
      'POST',
      '/api/v1/devices/register',
      body: {
        'deviceId': deviceId,
        'publicKey': publicKey,
        'name': name,
        'platform': 'android',
        'appVersion': _clientVersion,
      },
    );
    final map = (data as Map).cast<String, dynamic>();
    return CncpDevice(
      deviceId: '${map['deviceId'] ?? deviceId}',
      status: '${map['status'] ?? 'pending'}',
      name: name,
    );
  }

  Future<CncpLoginResult> login({
    required String email,
    required String password,
    required String deviceId,
  }) async {
    final data = await _request(
      'POST',
      '/api/v1/auth/login',
      body: {'email': email, 'password': password, 'deviceId': deviceId},
    );
    final map = (data as Map).cast<String, dynamic>();
    final serverTime = (map['serverTime'] as num?)?.toInt();
    if (serverTime != null) {
      clockOffset = serverTime - DateTime.now().millisecondsSinceEpoch ~/ 1000;
    }
    token = '${map['token']}';
    final accountJson = (map['account'] as Map?)?.cast<String, dynamic>() ?? {};
    final deviceJson = (map['device'] as Map?)?.cast<String, dynamic>() ?? {};
    return CncpLoginResult(
      token: token!,
      expiresAt: (map['expiresAt'] as num?)?.toInt() ?? 0,
      account: CncpAccount.fromJson(accountJson),
      device: CncpDevice(
        deviceId: '${deviceJson['deviceId'] ?? deviceId}',
        status: '${deviceJson['status'] ?? ''}',
        name: '${deviceJson['name'] ?? ''}',
      ),
      serverTime: serverTime ?? 0,
    );
  }

  Future<CncpAccount> account() async {
    final data = await _request('GET', '/api/v1/account', auth: true);
    final map = (data as Map).cast<String, dynamic>();
    final serverTime = (map['serverTime'] as num?)?.toInt();
    if (serverTime != null) {
      clockOffset = serverTime - DateTime.now().millisecondsSinceEpoch ~/ 1000;
    }
    return CncpAccount.fromJson(map);
  }

  Future<void> logout() async {
    try {
      await _request('POST', '/api/v1/auth/logout', auth: true);
    } catch (_) {
      // 退出登录不因服务端异常而中断
    }
    token = null;
  }

  /// 取配置并以信封解密，明文只留在内存里
  Future<CncpConfigResult> fetchConfig({
    required String deviceId,
    required String planId,
    required String privateKey,
    String? node,
    String? mode,
  }) async {
    final data = await _request(
      'POST',
      '/api/v1/config',
      auth: true,
      body: {
        'deviceId': deviceId,
        'planId': planId,
        'nonce': CncpCrypto.randomHex(16),
        'ts': now,
        'format': 'clash',
        if (node != null && node.isNotEmpty) 'node': node,
        if (mode != null && mode.isNotEmpty) 'mode': mode,
      },
    );
    final map = (data as Map).cast<String, dynamic>();
    final content = await CncpCrypto.decryptConfig(
      privateKeyB64: privateKey,
      ephemeralPublicKeyB64: '${map['ephPub']}',
      ivB64: '${map['iv']}',
      tagB64: '${map['tag']}',
      ciphertextB64: '${map['ciphertext']}',
    );
    return CncpConfigResult(
      content: content,
      format: '${map['format'] ?? 'clash'}',
      nodeCount: (map['nodeCount'] as num?)?.toInt() ?? 0,
      appliedNode: '${map['appliedNode'] ?? ''}',
      appliedMode: '${map['appliedMode'] ?? ''}',
      issuedAt: (map['issuedAt'] as num?)?.toInt() ?? 0,
      expiresAt: (map['expiresAt'] as num?)?.toInt() ?? 0,
    );
  }

  /// 取云端配置备份；云端还是空的时返回 null。
  ///
  /// 备份内容只有应用偏好，没有节点与订阅（见服务端 accountbackup.go）。
  Future<String?> fetchBackup() async {
    final data = await _request('GET', '/api/v1/backup', auth: true);
    if (data is! Map) {
      return null;
    }
    final config = data['config'];
    return config == null ? null : jsonEncode(config);
  }

  /// 上传云端配置备份（覆盖式，每账号只保留最新一份）。
  Future<void> uploadBackup(String payload) async {
    await _request(
      'POST',
      '/api/v1/backup',
      auth: true,
      body: {'config': payload},
    );
  }
}
