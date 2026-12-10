package store

import (
	"database/sql"
	"errors"
	"time"
)

// 本文件是「客户端日志上传 / 面板查看」的存储层（站长 2026-09-26 的要求）。
//
// 数据模型刻意**极简**：每台设备只留**最新一份**日志（PRIMARY KEY 是
// account_id + device_id）。理由见 schema.sql 里 client_logs 的说明 ——
// 它是"当前现场"，不是历史归档。

// SetAccountLogRequest 记下"站长请求上传日志"的时间；传 0 表示清除这个请求。
func (s *Store) SetAccountLogRequest(accountID string, at int64) error {
	result, err := s.db.Exec(
		`UPDATE accounts SET log_request_at = ?, updated_at = ? WHERE account_id = ?`,
		at, time.Now().Unix(), accountID)
	if err != nil {
		return err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}

	return nil
}

// SaveClientLog 写入/覆盖一台设备上传的日志，并**清掉待处理的请求**。
//
// 两件事必须在一个事务里：只写日志不清请求，会出现"站长点了请求上传，
// 客户端传上来了，但标记还在 → 下次同步又传一遍"，一直循环。
func (s *Store) SaveClientLog(log ClientLog) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}

	defer func() {
		_ = tx.Rollback()
	}()

	now := time.Now().Unix()

	if _, err := tx.Exec(
		`INSERT INTO client_logs
		   (account_id, device_id, platform, client_version, device_name, size_bytes, content, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(account_id, device_id) DO UPDATE SET platform = excluded.platform,
		                                                  client_version = excluded.client_version,
		                                                  device_name = excluded.device_name,
		                                                  size_bytes = excluded.size_bytes,
		                                                  content = excluded.content,
		                                                  updated_at = excluded.updated_at`,
		log.AccountID, log.DeviceID, log.Platform, log.ClientVersion,
		log.DeviceName, log.SizeBytes, log.Content, now,
	); err != nil {
		return err
	}

	if _, err := tx.Exec(
		`UPDATE accounts SET log_request_at = 0 WHERE account_id = ?`, log.AccountID,
	); err != nil {
		return err
	}

	return tx.Commit()
}

// ClientLogsByAccount 列出某账号下**每台设备一行**（不含正文）。
//
// 不取 content 是有意的：一台设备的日志可能几百 KB，账号页一次列十几台
// 就会把几十 MB 拉进内存再塞进模板 —— 面板只是为了"看有哪些设备传过、
// 什么时候传的"。正文在 ClientLog 里按需取。
func (s *Store) ClientLogsByAccount(accountID string) ([]ClientLog, error) {
	rows, err := s.db.Query(
		`SELECT account_id, device_id, platform, client_version, device_name, size_bytes, updated_at
		 FROM client_logs WHERE account_id = ? ORDER BY updated_at DESC`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var logs []ClientLog
	for rows.Next() {
		var item ClientLog
		if err := rows.Scan(
			&item.AccountID, &item.DeviceID, &item.Platform, &item.ClientVersion,
			&item.DeviceName, &item.SizeBytes, &item.UpdatedAt,
		); err != nil {
			return nil, err
		}

		logs = append(logs, item)
	}

	return logs, rows.Err()
}

// ClientLog 取一台设备的日志正文。
func (s *Store) ClientLog(accountID, deviceID string) (*ClientLog, error) {
	row := s.db.QueryRow(
		`SELECT account_id, device_id, platform, client_version, device_name, size_bytes, content, updated_at
		 FROM client_logs WHERE account_id = ? AND device_id = ?`, accountID, deviceID)

	var item ClientLog
	err := row.Scan(
		&item.AccountID, &item.DeviceID, &item.Platform, &item.ClientVersion,
		&item.DeviceName, &item.SizeBytes, &item.Content, &item.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	return &item, nil
}

// DeleteClientLog 删掉一台设备的日志。
func (s *Store) DeleteClientLog(accountID, deviceID string) error {
	result, err := s.db.Exec(
		`DELETE FROM client_logs WHERE account_id = ? AND device_id = ?`, accountID, deviceID)
	if err != nil {
		return err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}

	return nil
}

// DeleteClientLogsForAccount 删掉一个账号的全部客户端日志（撤销授权时用得上）。
func (s *Store) DeleteClientLogsForAccount(accountID string) (int64, error) {
	result, err := s.db.Exec(`DELETE FROM client_logs WHERE account_id = ?`, accountID)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}
