/// 服务端 /api/v1/meta 里客户端真正会用到的部分。
///
/// 契约见服务端 /docs/api：meta 无鉴权，登录前后都可以拉。
class CncpPopup {
  const CncpPopup({
    required this.active,
    required this.id,
    required this.title,
    required this.markdown,
    required this.closeDelaySeconds,
    required this.showMode,
  });

  final bool active;
  final String id;
  final String title;
  final String markdown;

  /// 关闭按钮倒计时秒数，0 表示立即可关。
  final int closeDelaySeconds;

  /// always / once / once_per_version
  final String showMode;

  factory CncpPopup.fromJson(Map<String, dynamic> json) => CncpPopup(
    active: json['active'] == true,
    id: '${json['id'] ?? ''}',
    title: '${json['title'] ?? ''}',
    markdown: '${json['markdown'] ?? ''}',
    closeDelaySeconds: (json['closeDelaySeconds'] as num?)?.toInt() ?? 0,
    showMode: '${json['showMode'] ?? 'once'}',
  );
}

class CncpConnectPassword {
  const CncpConnectPassword({required this.enabled, required this.hint});

  final bool enabled;

  /// 服务端只下发提示语，密码本身永远不下发。
  final String hint;

  factory CncpConnectPassword.fromJson(Map<String, dynamic> json) =>
      CncpConnectPassword(
        enabled: json['enabled'] == true,
        hint: '${json['hint'] ?? ''}',
      );
}

class CncpMeta {
  const CncpMeta({
    required this.siteName,
    required this.clientTitle,
    required this.announcement,
    required this.securityNotice,
    required this.purchaseUrl,
    required this.purchaseHint,
    required this.qq,
    required this.qqGroup,
    required this.feedbackGroup,
    required this.popup,
    required this.connectPassword,
    required this.serverTime,
    required this.androidLatestVersion,
    required this.androidForceUpdate,
    required this.androidDownloadUrl,
  });

  final String siteName;
  final String clientTitle;
  final String announcement;
  final String securityNotice;
  final String purchaseUrl;
  final String purchaseHint;
  final String qq;
  final String qqGroup;
  final String feedbackGroup;
  final CncpPopup popup;
  final CncpConnectPassword connectPassword;
  final int serverTime;

  // ---- 热更新（安卓） ----
  // 服务端「站点设置」里配 android_latest_client_version 后下发；
  // 空 = 没有发布新版本，客户端不做任何提示。
  final String androidLatestVersion;
  final bool androidForceUpdate;
  final String androidDownloadUrl;

  bool get hasAnnouncement => announcement.trim().isNotEmpty;

  factory CncpMeta.fromJson(Map<String, dynamic> json) {
    final contact =
        (json['contact'] as Map?)?.cast<String, dynamic>() ?? const {};
    return CncpMeta(
      siteName: '${json['siteName'] ?? ''}',
      clientTitle: '${json['clientTitle'] ?? ''}',
      announcement: '${json['announcement'] ?? ''}',
      securityNotice: '${json['securityNotice'] ?? ''}',
      purchaseUrl: '${json['purchaseUrl'] ?? ''}',
      purchaseHint: '${contact['purchaseHint'] ?? json['purchaseHint'] ?? ''}',
      qq: '${contact['qq'] ?? json['qqNumber'] ?? ''}',
      qqGroup: '${contact['qqGroup'] ?? json['qqGroup'] ?? ''}',
      feedbackGroup: '${json['feedbackGroup'] ?? ''}',
      popup: CncpPopup.fromJson(
        (json['popup'] as Map?)?.cast<String, dynamic>() ?? const {},
      ),
      connectPassword: CncpConnectPassword.fromJson(
        (json['connectPassword'] as Map?)?.cast<String, dynamic>() ??
            const {},
      ),
      serverTime: (json['serverTime'] as num?)?.toInt() ?? 0,
      androidLatestVersion: '${json['androidLatestVersion'] ?? ''}',
      androidForceUpdate: json['androidForceUpdate'] == true,
      androidDownloadUrl: '${json['androidDownloadUrl'] ?? ''}',
    );
  }
}

/// 站点公开统计。
class CncpStats {
  const CncpStats({
    required this.onlineUsers,
    required this.todayConnections,
    required this.totalConnections,
  });

  final int onlineUsers;
  final int todayConnections;
  final int totalConnections;

  factory CncpStats.fromJson(Map<String, dynamic> json) => CncpStats(
    onlineUsers: (json['onlineUsers'] as num?)?.toInt() ?? 0,
    todayConnections: (json['todayConnections'] as num?)?.toInt() ?? 0,
    totalConnections: (json['totalConnections'] as num?)?.toInt() ?? 0,
  );
}
