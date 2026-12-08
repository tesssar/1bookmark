// Package store 是数据层：SQLite 打开与建表、书签树查询、整树导入导出。
//
// 设计要点（详见项目简报第九节）：
//   - folders 与 links 共用同一父级下的同一套 sort_order 序号，
//     这样导入浏览器 HTML 时文件夹与书签的交错原始顺序才能原样保留。
//   - 层级用邻接表 parent_id 自关联，NULL 表示根层。
//   - 删除一律软删除（deleted_at），updated_at 记毫秒时间戳，为后续双向同步预留。
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"strings"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// ErrNotFound 表示按 uid 查不到记录，或记录已被软删除。
var ErrNotFound = errors.New("store: 未找到记录")

// Store 是数据层入口。
type Store struct {
	db *sql.DB
}

// Open 打开（必要时创建）SQLite 数据库并完成建表。
func Open(path string) (*Store, error) {
	dsn := fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)",
		path,
	)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开数据库: %w", err)
	}
	// 单连接：写操作天然串行，避免 SQLITE_BUSY。个人书签服务的并发量用不到连接池。
	db.SetMaxOpenConns(1)

	s := &Store{db: db}
	if err := s.migrate(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate(ctx context.Context) error {
	for _, stmt := range splitStatements(schemaSQL) {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("建表失败: %w", err)
		}
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO meta(key, value) VALUES('schema_version', '1')
		 ON CONFLICT(key) DO NOTHING`)
	if err != nil {
		return fmt.Errorf("写入 schema_version: %w", err)
	}
	return nil
}

// splitStatements 按分号切分 DDL。schema 里不含带分号的字符串字面量，够用。
func splitStatements(text string) []string {
	var out []string
	for _, part := range strings.Split(text, ";") {
		if strings.TrimSpace(part) != "" {
			out = append(out, part)
		}
	}
	return out
}

// GetMeta 读取 meta 键值，键不存在时返回 ErrNotFound。
func (s *Store) GetMeta(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("读取 meta[%s]: %w", key, err)
	}
	return v, nil
}

// SetMeta 写入或覆盖 meta 键值。
func (s *Store) SetMeta(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO meta(key, value) VALUES(?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	if err != nil {
		return fmt.Errorf("写入 meta[%s]: %w", key, err)
	}
	return nil
}

// newUID 生成 UUID v4，不依赖第三方库。
func newUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("生成 uid: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
