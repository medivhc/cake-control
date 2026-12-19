package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
)

// BackupInfo 是对备份文件的校验摘要。
type BackupInfo struct {
	Path          string `json:"path"`
	SizeBytes     int64  `json:"size_bytes"`
	SHA256        string `json:"sha256"`
	SchemaVersion int    `json:"schema_version"`
	Migrations    int    `json:"migrations"`
}

// VerifyBackup 以只读方式打开备份文件，校验 SQLite integrity_check、
// 嵌入迁移版本与 checksum，并返回文件大小/哈希摘要。它不修改备份文件。
func VerifyBackup(ctx context.Context, path string) (BackupInfo, error) {
	var info BackupInfo
	if path == "" {
		return info, errors.New("store: backup path is required")
	}
	st, err := os.Stat(path)
	if err != nil {
		return info, fmt.Errorf("store: stat backup: %w", err)
	}
	if !st.Mode().IsRegular() {
		return info, fmt.Errorf("store: backup %q is not a regular file", path)
	}
	if st.Size() == 0 {
		return info, errors.New("store: backup file is empty")
	}
	info.Path = path
	info.SizeBytes = st.Size()

	db, err := Open(ctx, OpenOptions{Path: path, ReadOnly: true})
	if err != nil {
		return info, fmt.Errorf("store: open backup: %w", err)
	}
	defer db.Close()
	var integrity string
	if err := db.db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil {
		return info, fmt.Errorf("store: backup integrity check: %w", err)
	}
	if integrity != "ok" {
		return info, fmt.Errorf("store: backup integrity check failed: %s", integrity)
	}
	expected, err := expectedMigrations()
	if err != nil {
		return info, err
	}
	rows, err := db.db.QueryContext(ctx, `SELECT version, checksum FROM schema_migrations ORDER BY version`)
	if err != nil {
		return info, fmt.Errorf("store: backup migrations unreadable: %w", err)
	}
	got := make(map[int]string)
	for rows.Next() {
		var version int
		var sum string
		if err := rows.Scan(&version, &sum); err != nil {
			_ = rows.Close()
			return info, fmt.Errorf("store: backup migrations unreadable: %w", err)
		}
		got[version] = sum
		if version > info.SchemaVersion {
			info.SchemaVersion = version
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return info, fmt.Errorf("store: backup migrations unreadable: %w", err)
	}
	if err := rows.Close(); err != nil {
		return info, fmt.Errorf("store: backup migrations close: %w", err)
	}
	if len(got) != len(expected) {
		return info, fmt.Errorf("store: backup schema mismatch: got %d migrations, want %d", len(got), len(expected))
	}
	for _, want := range expected {
		gotSum, ok := got[want.version]
		if !ok {
			return info, fmt.Errorf("store: backup migration %d (%s) missing", want.version, want.name)
		}
		if gotSum != want.checksum {
			return info, fmt.Errorf("store: backup migration %d (%s) checksum mismatch", want.version, want.name)
		}
	}
	if err := db.Close(); err != nil {
		return info, fmt.Errorf("store: close backup: %w", err)
	}
	sum, err := fileSHA256(path)
	if err != nil {
		return info, err
	}
	info.SHA256 = sum
	info.Migrations = len(expected)
	return info, nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("store: hash backup: %w", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("store: hash backup: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// fsyncPath 对目录/文件执行尽力 fsync，保证 rename 后的持久性。
func fsyncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func fsyncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
