package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// 账户、会话与登录失败计数。
//
// 密码只存 bcrypt 哈希，明文从不落库；会话令牌只存 sha256，数据库泄漏也无法反推 Cookie。

// ErrNoAccount 表示还没有设置过密码。
var ErrNoAccount = errors.New("store: 尚未设置账户")

// ---------- 账户 ----------

// HasAccount 报告是否已经设置过密码。
func (s *Store) HasAccount(ctx context.Context) (bool, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth WHERE id = 1`).Scan(&n); err != nil {
		return false, fmt.Errorf("查询账户: %w", err)
	}
	return n > 0, nil
}

// Username 读出当前用户名。库里没有账户时返回 ErrNoAccount。
func (s *Store) Username(ctx context.Context) (string, error) {
	var u string
	err := s.db.QueryRowContext(ctx, `SELECT username FROM auth WHERE id = 1`).Scan(&u)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNoAccount
	}
	if err != nil {
		return "", fmt.Errorf("读取用户名: %w", err)
	}
	return u, nil
}

// SetUsername 写入或覆盖用户名。
func (s *Store) SetUsername(ctx context.Context, username string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO auth(id, username, password_hash, updated_at) VALUES(1, ?, '', ?)
		 ON CONFLICT(id) DO UPDATE SET username   = excluded.username,
		                                 updated_at = excluded.updated_at`,
		username, time.Now().UnixMilli())
	if err != nil {
		return fmt.Errorf("写入用户名: %w", err)
	}
	return nil
}

// PasswordHash 读出当前密码的 bcrypt 哈希。
func (s *Store) PasswordHash(ctx context.Context) (string, error) {
	var h string
	err := s.db.QueryRowContext(ctx, `SELECT password_hash FROM auth WHERE id = 1`).Scan(&h)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNoAccount
	}
	if err != nil {
		return "", fmt.Errorf("读取密码哈希: %w", err)
	}
	return h, nil
}

// SetPassword 写入或覆盖密码哈希。
func (s *Store) SetPassword(ctx context.Context, hash string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO auth(id, username, password_hash, updated_at) VALUES(1, 'admin', ?, ?)
		 ON CONFLICT(id) DO UPDATE SET password_hash = excluded.password_hash,
		                                 updated_at   = excluded.updated_at`,
		hash, time.Now().UnixMilli())
	if err != nil {
		return fmt.Errorf("写入密码哈希: %w", err)
	}
	return nil
}

// SetCredentials 同时写入用户名与密码哈希（改账户信息时用，保证只成功一半时不留脏数据）。
func (s *Store) SetCredentials(ctx context.Context, username, hash string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO auth(id, username, password_hash, updated_at) VALUES(1, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET username      = excluded.username,
		                                 password_hash = excluded.password_hash,
		                                 updated_at    = excluded.updated_at`,
		username, hash, time.Now().UnixMilli())
	if err != nil {
		return fmt.Errorf("写入账户: %w", err)
	}
	return nil
}

// PasswordUpdatedAt 读出密码最后修改时间（毫秒）。
func (s *Store) PasswordUpdatedAt(ctx context.Context) (int64, error) {
	var t int64
	err := s.db.QueryRowContext(ctx, `SELECT updated_at FROM auth WHERE id = 1`).Scan(&t)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNoAccount
	}
	if err != nil {
		return 0, fmt.Errorf("读取密码修改时间: %w", err)
	}
	return t, nil
}

// ---------- 会话 ----------

// CreateSession 生成一个新会话，返回明文令牌与过期时间（毫秒）。
// 明文令牌只在这一次返回给调用方，库里只留它的 sha256。
func (s *Store) CreateSession(ctx context.Context, ttl time.Duration) (string, int64, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", 0, fmt.Errorf("生成会话令牌: %w", err)
	}
	token := hex.EncodeToString(b[:])
	now := time.Now()
	exp := now.Add(ttl).UnixMilli()

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions(token_hash, created_at, expires_at) VALUES(?, ?, ?)`,
		hashToken(token), now.UnixMilli(), exp); err != nil {
		return "", 0, fmt.Errorf("写入会话: %w", err)
	}
	// 顺手清掉过期会话，免得表无限增长
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, now.UnixMilli()); err != nil {
		return "", 0, fmt.Errorf("清理过期会话: %w", err)
	}
	return token, exp, nil
}

// SessionValid 校验令牌是否有效（存在且未过期）。
func (s *Store) SessionValid(ctx context.Context, token string) (bool, error) {
	if token == "" {
		return false, nil
	}
	var exp int64
	err := s.db.QueryRowContext(ctx,
		`SELECT expires_at FROM sessions WHERE token_hash = ?`, hashToken(token)).Scan(&exp)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("查询会话: %w", err)
	}
	return exp > time.Now().UnixMilli(), nil
}

// DeleteSession 注销一个会话；令牌不存在不算错。
func (s *Store) DeleteSession(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, hashToken(token)); err != nil {
		return fmt.Errorf("删除会话: %w", err)
	}
	return nil
}

// DeleteAllSessions 清空全部会话（改密码后调用，强制其它设备重新登录）。
func (s *Store) DeleteAllSessions(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions`); err != nil {
		return fmt.Errorf("清空会话: %w", err)
	}
	return nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ---------- 登录失败计数 ----------

// LoginLock 报告该 IP 当前是否处于锁定期，返回解锁时间（毫秒，未锁定时为 0）。
func (s *Store) LoginLock(ctx context.Context, ip string, now int64) (bool, int64, error) {
	var until sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		`SELECT locked_until FROM login_attempts WHERE ip = ?`, ip).Scan(&until)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("查询登录锁定: %w", err)
	}
	if until.Valid && until.Int64 > now {
		return true, until.Int64, nil
	}
	return false, 0, nil
}

// RecordLoginFailure 记一次登录失败，返回累计失败次数与锁定截止时间（未锁定时为 0）。
// 达到 maxFails 次就锁 lockFor 毫秒。
func (s *Store) RecordLoginFailure(ctx context.Context, ip string, now int64, maxFails int, lockFor time.Duration) (int, int64, error) {
	var count int
	var until sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		`SELECT fail_count, locked_until FROM login_attempts WHERE ip = ?`, ip).Scan(&count, &until)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, 0, fmt.Errorf("读取失败计数: %w", err)
	}

	// 上一轮锁定已经过期：重新计数
	if until.Valid && until.Int64 <= now {
		count = 0
	}
	count++

	var lockedUntil int64
	if count >= maxFails {
		lockedUntil = now + lockFor.Milliseconds()
	}

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO login_attempts(ip, fail_count, locked_until, updated_at) VALUES(?, ?, ?, ?)
		 ON CONFLICT(ip) DO UPDATE SET fail_count   = excluded.fail_count,
		                                 locked_until = excluded.locked_until,
		                                 updated_at   = excluded.updated_at`,
		ip, count, nullableInt(lockedUntil), now); err != nil {
		return 0, 0, fmt.Errorf("写入失败计数: %w", err)
	}
	return count, lockedUntil, nil
}

// ClearLoginFailures 登录成功后清掉该 IP 的失败记录。
func (s *Store) ClearLoginFailures(ctx context.Context, ip string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM login_attempts WHERE ip = ?`, ip); err != nil {
		return fmt.Errorf("清除失败计数: %w", err)
	}
	return nil
}

func nullableInt(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}
