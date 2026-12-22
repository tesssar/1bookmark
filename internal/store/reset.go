package store

import (
	"context"
	"fmt"
)

// 恢复出厂设置。

// ResetAll 把书签、外观设置、导入选项全部清空，回到刚装好的状态。
//
// 刻意保留三样东西：
//   - auth（账户密码）：清掉的话用户会被锁在门外，只能删库重来
//   - sessions（登录会话）：清掉的话当前这次操作做完就要重新登录
//   - login_attempts（失败计数）：与书签数据无关，保留可以让锁定状态自然过期
//
// 删除是硬删除而不是软删除：出厂重置的语义就是「当这些数据从没存在过」，
// 留着墓碑会让后续导入的 uid 与 sort_order 判断变复杂。
func (s *Store) ResetAll(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开启事务: %w", err)
	}
	defer tx.Rollback()

	// 外键约束在语句结束时才检查。先删 links 再删 folders：
	// 两张表都清空后不存在任何悬空引用，不会触发外键错误。
	// （PRAGMA foreign_keys 在事务内是 no-op，不能靠它绕过检查。）
	for _, stmt := range []string{
		`DELETE FROM links`,
		`DELETE FROM folders`,
		// schema_version 属于结构信息，不算用户数据
		`DELETE FROM meta WHERE key <> 'schema_version'`,
		// 自增序号也归零，新建节点的 id 从 1 重新开始
		`DELETE FROM sqlite_sequence WHERE name IN ('folders','links')`,
		// 同步令牌一并撤销：重置后不应该还能用旧令牌把书签推回来
		`DELETE FROM sync_tokens`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("清空数据（%s）: %w", stmt, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交事务: %w", err)
	}
	return nil
}
