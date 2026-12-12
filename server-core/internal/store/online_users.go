package store

import (
	"fmt"
)

// SetDeviceVersion 记录设备最近一次上报的客户端版本。
//
// 写入点：设备注册（appVersion）与每一次心跳（心跳带版本，用户升级后
// 这条会跟着变）。单独一条 UPDATE 而不是塞进 UpsertDevice：心跳频率高，
// 不该为改一个字段重写整行。
func (s *Store) SetDeviceVersion(deviceID string, version string) error {
	if deviceID == "" || version == "" {
		return nil
	}

	if _, err := s.db.Exec(
		`UPDATE devices SET client_version = ? WHERE device_id = ?`,
		version, deviceID); err != nil {
		return fmt.Errorf("store: failed to record device version：%w", err)
	}

	return nil
}

// OnlineUser 是「在线用户」页的一行：一台最近有动静的设备。
type OnlineUser struct {
	DeviceID      string
	AccountID     string
	QQ            string
	DeviceName    string
	Platform      string
	ClientVersion string
	IP            string
	LastSeenAt    int64 // 最近一次心跳/出现（判定"在线"的依据）
	SecondsToday  int64 // 今日在线时长（该账号所有设备合计）
}

// OnlineUsers 返回最近 [cutoff, now] 内有心跳的设备，按最近活跃倒序。
//
// "在线"的判定交给调用方（传 cutoff = now - 在线阈值）。
func (s *Store) OnlineUsers(cutoff int64, today string) ([]OnlineUser, error) {
	rows, err := s.db.Query(
		`SELECT c.device_id,
		        c.account_id,
		        COALESCE(a.qq, ''),
		        COALESCE(d.name, ''),
		        d.platform,
		        COALESCE(d.client_version, ''),
		        COALESCE(d.last_seen_ip, ''),
		        c.last_at,
		        COALESCE((SELECT SUM(cd.seconds) FROM connection_daily cd
		                  WHERE cd.account_id = c.account_id AND cd.day = ?), 0)
		 FROM connection_cursor c
		 JOIN devices d ON d.device_id = c.device_id
		 LEFT JOIN accounts a ON a.account_id = c.account_id
		 WHERE c.last_at >= ?
		 ORDER BY c.last_at DESC`,
		today, cutoff,
	)
	if err != nil {
		return nil, fmt.Errorf("store: 读取在线用户失败：%w", err)
	}

	defer rows.Close()

	users := make([]OnlineUser, 0, 16)

	for rows.Next() {
		var u OnlineUser

		if err := rows.Scan(
			&u.DeviceID, &u.AccountID, &u.QQ, &u.DeviceName,
			&u.Platform, &u.ClientVersion, &u.IP,
			&u.LastSeenAt, &u.SecondsToday,
		); err != nil {
			return nil, fmt.Errorf("store: 读取在线用户失败：%w", err)
		}

		users = append(users, u)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: 读取在线用户失败：%w", err)
	}

	return users, nil
}
