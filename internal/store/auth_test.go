package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAccountLifecycle(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	has, err := s.HasAccount(ctx)
	if err != nil {
		t.Fatalf("HasAccount: %v", err)
	}
	if has {
		t.Fatal("新库不该有账户")
	}
	if _, err := s.PasswordHash(ctx); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("未设账户时应返回 ErrNoAccount，实际 %v", err)
	}

	if err := s.SetPassword(ctx, "hash-1"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	if has, _ := s.HasAccount(ctx); !has {
		t.Fatal("设密码后应有账户")
	}
	h, err := s.PasswordHash(ctx)
	if err != nil || h != "hash-1" {
		t.Fatalf("PasswordHash = %q, %v", h, err)
	}

	// 覆盖写：仍然只有一行（id = 1）
	if err := s.SetPassword(ctx, "hash-2"); err != nil {
		t.Fatalf("SetPassword 覆盖: %v", err)
	}
	if h, _ := s.PasswordHash(ctx); h != "hash-2" {
		t.Fatalf("覆盖后应是 hash-2，实际 %q", h)
	}
	if _, err := s.PasswordUpdatedAt(ctx); err != nil {
		t.Fatalf("PasswordUpdatedAt: %v", err)
	}
}

func TestSessionLifecycle(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	// 空令牌与未知令牌都无效
	if ok, _ := s.SessionValid(ctx, ""); ok {
		t.Fatal("空令牌不该有效")
	}
	if ok, _ := s.SessionValid(ctx, "nope"); ok {
		t.Fatal("未知令牌不该有效")
	}

	token, exp, err := s.CreateSession(ctx, time.Hour)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if len(token) != 64 {
		t.Fatalf("令牌应是 64 位十六进制，实际 %d 位", len(token))
	}
	if exp <= time.Now().UnixMilli() {
		t.Fatal("过期时间应在未来")
	}
	if ok, err := s.SessionValid(ctx, token); err != nil || !ok {
		t.Fatalf("新会话应有效: %v %v", ok, err)
	}

	// 两个会话互不影响
	other, _, err := s.CreateSession(ctx, time.Hour)
	if err != nil {
		t.Fatalf("CreateSession 第二个: %v", err)
	}
	if other == token {
		t.Fatal("两次生成的令牌不该相同")
	}

	if err := s.DeleteSession(ctx, token); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if ok, _ := s.SessionValid(ctx, token); ok {
		t.Fatal("注销后不该有效")
	}
	if ok, _ := s.SessionValid(ctx, other); !ok {
		t.Fatal("另一个会话不该受影响")
	}
	// 重复注销不算错
	if err := s.DeleteSession(ctx, token); err != nil {
		t.Fatalf("重复注销不该报错: %v", err)
	}

	// 已过期的会话无效
	expired, _, err := s.CreateSession(ctx, -time.Minute)
	if err != nil {
		t.Fatalf("CreateSession 过期: %v", err)
	}
	if ok, _ := s.SessionValid(ctx, expired); ok {
		t.Fatal("过期会话不该有效")
	}

	if err := s.DeleteAllSessions(ctx); err != nil {
		t.Fatalf("DeleteAllSessions: %v", err)
	}
	if ok, _ := s.SessionValid(ctx, other); ok {
		t.Fatal("清空后不该还有效")
	}
}

func TestLoginAttempts(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	const ip = "203.0.113.7"
	now := time.Now().UnixMilli()

	// 没有记录时不算锁定
	locked, until, err := s.LoginLock(ctx, ip, now)
	if err != nil || locked || until != 0 {
		t.Fatalf("初始不该锁定: %v %v %v", locked, until, err)
	}

	// 连续失败但还没到上限
	for i := 1; i < 5; i++ {
		count, lockedUntil, err := s.RecordLoginFailure(ctx, ip, now, 5, 15*time.Minute)
		if err != nil {
			t.Fatalf("RecordLoginFailure 第 %d 次: %v", i, err)
		}
		if count != i {
			t.Fatalf("第 %d 次失败应累计为 %d，实际 %d", i, i, count)
		}
		if lockedUntil != 0 {
			t.Fatalf("未到上限不该锁定，实际 %d", lockedUntil)
		}
	}

	// 第 5 次触发锁定
	count, lockedUntil, err := s.RecordLoginFailure(ctx, ip, now, 5, 15*time.Minute)
	if err != nil {
		t.Fatalf("RecordLoginFailure 第 5 次: %v", err)
	}
	if count != 5 || lockedUntil == 0 {
		t.Fatalf("第 5 次应锁定: count=%d until=%d", count, lockedUntil)
	}

	locked, until, err = s.LoginLock(ctx, ip, now)
	if err != nil || !locked {
		t.Fatalf("应处于锁定期: %v %v", locked, err)
	}
	if until != lockedUntil {
		t.Fatalf("解锁时间不一致: %d vs %d", until, lockedUntil)
	}

	// 锁定期过后重新计数
	after := lockedUntil + 1
	locked, _, err = s.LoginLock(ctx, ip, after)
	if err != nil || locked {
		t.Fatalf("锁定期过后不该还锁定: %v %v", locked, err)
	}
	count, lockedUntil, err = s.RecordLoginFailure(ctx, ip, after, 5, 15*time.Minute)
	if err != nil {
		t.Fatalf("锁定期后失败: %v", err)
	}
	if count != 1 || lockedUntil != 0 {
		t.Fatalf("锁定期后应从 1 重新计数: count=%d until=%d", count, lockedUntil)
	}

	// 登录成功后清掉
	if err := s.ClearLoginFailures(ctx, ip); err != nil {
		t.Fatalf("ClearLoginFailures: %v", err)
	}
	count, _, err = s.RecordLoginFailure(ctx, ip, after, 5, 15*time.Minute)
	if err != nil {
		t.Fatalf("清除后再失败: %v", err)
	}
	if count != 1 {
		t.Fatalf("清除后应从 1 计数，实际 %d", count)
	}

	// 其它 IP 不受影响
	if locked, _, _ := s.LoginLock(ctx, "198.51.100.9", now); locked {
		t.Fatal("别的 IP 不该被锁")
	}
}
