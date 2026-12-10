package store

import (
	"database/sql"
	"errors"
)

// MaxAccountBackupBytes 是云端配置备份的体积上限。
//
// 备份里只有应用偏好（界面设置），正常几十 KB 就到头了；上限只防
// 客户端异常时把几百 MB 的东西塞进库。
const MaxAccountBackupBytes = 256 * 1024

// ErrAccountBackupTooLarge 表示备份内容超出上限。
var ErrAccountBackupTooLarge = errors.New("备份内容过大")

// SaveAccountBackup 覆盖式保存该账号的配置备份。
//
// 备份语义是「云端 = 这个账号的最新一份配置」，所以直接 upsert，
// 不留历史 —— 历史只会让「我恢复的到底是哪一份」变得更难回答。
func (s *Store) SaveAccountBackup(accountID, config string, now int64) error {
	if len(config) > MaxAccountBackupBytes {
		return ErrAccountBackupTooLarge
	}
	_, err := s.db.Exec(
		`INSERT INTO account_backups (account_id, config, updated_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(account_id) DO UPDATE
		 SET config = excluded.config, updated_at = excluded.updated_at`,
		accountID, config, now,
	)
	return err
}

// AccountBackup 返回该账号的配置备份与更新时间。
//
// 没有备份时返回 ("", 0, nil)：调用方据此走「云端还是空的」分支
// （客户端首次登录自动上传）。
func (s *Store) AccountBackup(accountID string) (string, int64, error) {
	var config string
	var updatedAt int64
	err := s.db.QueryRow(
		`SELECT config, updated_at FROM account_backups WHERE account_id = ?`,
		accountID,
	).Scan(&config, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	return config, updatedAt, nil
}
