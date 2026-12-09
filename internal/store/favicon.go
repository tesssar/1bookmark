package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// favicon 缓存索引。图片本体落在数据目录 favicons/ 下，这里只存索引与 LRU 判据。
//
// 状态机（见 schema.sql 注释）：
//
//	pending —— 已排队等抓取，页面显示首字符图标
//	ok      —— 图标已落盘，固化进数据，之后不再刷新
//	failed  —— 重试到上限仍抓不到，永久保留首字符图标
//
// 只有「刷新所有图标」会清库重来。

// Favicon 是一条 favicon 缓存记录。
type Favicon struct {
	Host      string
	File      string // 相对 favicons 目录的文件名
	Bytes     int64
	Status    string // pending / ok / failed
	Attempts  int    // 已尝试次数
	FetchedAt int64 // 抓取时间（毫秒）
}

// FaviconStatus 取出该域名的缓存记录。第二个返回值表示有没有记录。
func (s *Store) FaviconStatus(ctx context.Context, host string) (Favicon, bool, error) {
	var f Favicon
	err := s.db.QueryRowContext(ctx,
		`SELECT host, file, bytes, status, attempts, fetched_at FROM favicons WHERE host = ?`, host).
		Scan(&f.Host, &f.File, &f.Bytes, &f.Status, &f.Attempts, &f.FetchedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Favicon{}, false, nil
	}
	if err != nil {
		return Favicon{}, false, fmt.Errorf("读取 favicon[%s]: %w", host, err)
	}
	return f, true, nil
}

// SaveFavicon 写入或覆盖一条缓存记录。
func (s *Store) SaveFavicon(ctx context.Context, f Favicon) error {
	now := time.Now().UnixMilli()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO favicons(host, file, bytes, status, attempts, fetched_at, last_used_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(host) DO UPDATE SET
		   file         = excluded.file,
		   bytes        = excluded.bytes,
		   status       = excluded.status,
		   attempts     = excluded.attempts,
		   fetched_at   = excluded.fetched_at,
		   last_used_at = excluded.last_used_at`,
		f.Host, f.File, f.Bytes, f.Status, f.Attempts, now, now)
	if err != nil {
		return fmt.Errorf("写入 favicon[%s]: %w", f.Host, err)
	}
	return nil
}

// QueueFavicons 把一批域名登记为 pending（等待抓取）。
//
// 已经存在的记录不会被覆盖：ok 的图标已经固化，failed 的已经判死，
// 都不该被这次排队推翻。只有完全没记录、或者记录是 pending 的域名会被刷新时间戳。
func (s *Store) QueueFavicons(ctx context.Context, hosts []string) error {
	for _, h := range hosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			continue
		}
		now := time.Now().UnixMilli()
		_, err := s.db.ExecContext(ctx,
			`INSERT INTO favicons(host, file, bytes, status, attempts, fetched_at, last_used_at)
			 VALUES(?, '', 0, 'pending', 0, ?, ?)
			 ON CONFLICT(host) DO UPDATE SET
			   status       = CASE WHEN favicons.status IN ('ok', 'failed') THEN favicons.status ELSE 'pending' END,
			   fetched_at   = excluded.fetched_at,
			   last_used_at = excluded.last_used_at`,
			h, now, now)
		if err != nil {
			return fmt.Errorf("排队 favicon[%s]: %w", h, err)
		}
	}
	return nil
}

// PendingFavicons 列出所有处于 pending 状态的域名，供后台 worker 领取。
func (s *Store) PendingFavicons(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT host FROM favicons WHERE status = 'pending' ORDER BY last_used_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("列出待抓 favicon: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, fmt.Errorf("遍历待抓 favicon: %w", err)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// ClaimPendingFavicons 领取一批待抓域名。
//
// 选中的条件是 status='pending' 且 attempts < maxAttempts：
// 试够次数的域名自动退出候选，不会再被抓。
//
// 这里**不**改 attempts —— 一次抓取内部的多次尝试由 worker 负责，
// 全部结束后统一结算。这样「同一个域名隔 3 秒重试」才能在一次抓取里完成，
// 而不是被摊到后面几轮去（那样两次尝试之间会隔上好几十秒）。
//
// 排序按 last_attempt_at：刚试过的排最后，一批里不会反复挑同一个。
func (s *Store) ClaimPendingFavicons(ctx context.Context, limit, maxAttempts int) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT host FROM favicons
		 WHERE status = 'pending' AND attempts < ?
		 ORDER BY last_attempt_at ASC, last_used_at ASC
		 LIMIT ?`, maxAttempts, limit)
	if err != nil {
		return nil, fmt.Errorf("列出待抓 favicon: %w", err)
	}
	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			rows.Close()
			return nil, fmt.Errorf("遍历待抓 favicon: %w", err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("遍历待抓 favicon: %w", err)
	}
	// 必须先读完并关掉 rows 才能安全返回：连接池只有一条连接时，
	// rows 还开着就写会永远等不到连接（死锁）。
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("关闭待抓 favicon: %w", err)
	}
	return out, nil
}

// FinishFaviconAttempt 结算一个域名的抓取结果。
//
// totalAttempts 是这次实际尝试了几次，会累加进库里 —— 进程重启不会清零，
// 失败三次是永久的，不是「这次没赶上」。
//
// 抓到了：状态写成 ok，图标固化进磁盘，之后永不刷新。
// 没抓到：试够了就判死成 failed，永久保留首字符图标，不再重试；
// 没试够就继续保持 pending，等下一轮。
//
// 这一步必须无条件落库。旧实现里「失败」只在重试循环正常跑完时才写，
// 一旦中途超时退出，记录就永远卡在 pending，于是每次打开页面都要重抓一遍 ——
// 正是要根治的那个毛病。
func (s *Store) FinishFaviconAttempt(ctx context.Context, host string, totalAttempts int, ok bool, file string, size int64) error {
	now := time.Now().UnixMilli()
	if totalAttempts <= 0 {
		totalAttempts = 1
	}
	if ok {
		_, err := s.db.ExecContext(ctx,
			`UPDATE favicons SET file = ?, bytes = ?, status = 'ok',
			   attempts = attempts + ?, fetched_at = ?, last_used_at = ?
			 WHERE host = ?`, file, size, totalAttempts, now, now, host)
		if err != nil {
			return fmt.Errorf("写入 favicon[%s]: %w", host, err)
		}
		return nil
	}
	// 没抓到：清掉可能残留的文件字段，状态由累计尝试次数决定。
	// UPDATE 里的表达式用的都是更新前的值，所以 attempts + ? 不会重复累加。
	_, err := s.db.ExecContext(ctx,
		`UPDATE favicons SET file = '', bytes = 0,
		   attempts = attempts + ?,
		   status = CASE WHEN attempts + ? >= ? THEN 'failed' ELSE 'pending' END,
		   fetched_at = ?, last_used_at = ?
		 WHERE host = ?`, totalAttempts, totalAttempts, totalAttempts, now, now, host)
	if err != nil {
		return fmt.Errorf("结算 favicon[%s]: %w", host, err)
	}
	return nil
}

// TouchFavicon 把某条记录标记为刚刚用过，LRU 淘汰时它会被排到最后。
//
// 只在距离上次更新超过一天时才真写库：图标墙一次请求几十个图标，
// 每次打开页面都把这几十行 UPDATE 一遍毫无意义（LRU 只需要「大概多久没用过」，
// 天级粒度足够），还会让 SQLite 一直有写事务在排队。
func (s *Store) TouchFavicon(ctx context.Context, host string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE favicons SET last_used_at = ?
		 WHERE host = ? AND last_used_at < ?`,
		time.Now().UnixMilli(), host, time.Now().Add(-24*time.Hour).UnixMilli())
	if err != nil {
		return fmt.Errorf("更新 favicon 使用时间[%s]: %w", host, err)
	}
	return nil
}

// TotalFaviconBytes 返回缓存占用的总字节数。
func (s *Store) TotalFaviconBytes(ctx context.Context) (int64, error) {
	var total sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT SUM(bytes) FROM favicons`).Scan(&total); err != nil {
		return 0, fmt.Errorf("统计 favicon 占用: %w", err)
	}
	return total.Int64, nil
}

// EvictFavicons 把总占用压到 limit 以内，按 last_used_at 从旧到新淘汰，
// 返回被淘汰的记录（调用方负责删对应的文件）。
//
// 只淘汰 status = 'ok' 的记录：pending / failed 记录不占磁盘，
// 留着能避免对同一个取不到的站点反复发起网络请求。
func (s *Store) EvictFavicons(ctx context.Context, limit int64) ([]Favicon, error) {
	total, err := s.TotalFaviconBytes(ctx)
	if err != nil {
		return nil, err
	}
	if total <= limit {
		return nil, nil
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT host, file, bytes, status, attempts, fetched_at FROM favicons
		 WHERE status = 'ok' ORDER BY last_used_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("读取 favicon 淘汰候选: %w", err)
	}

	var victims []Favicon
	freed := int64(0)
	for rows.Next() {
		var f Favicon
		if err := rows.Scan(&f.Host, &f.File, &f.Bytes, &f.Status, &f.Attempts, &f.FetchedAt); err != nil {
			rows.Close()
			return nil, fmt.Errorf("遍历 favicon 淘汰候选: %w", err)
		}
		victims = append(victims, f)
		freed += f.Bytes
		if total-freed <= limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("遍历 favicon 淘汰候选: %w", err)
	}
	// 必须先放掉这个连接再写：连接池只有一条连接时，
	// rows 还开着就去 DELETE 会永远等不到连接（死锁）。
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("关闭 favicon 淘汰候选: %w", err)
	}

	for _, f := range victims {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM favicons WHERE host = ?`, f.Host); err != nil {
			return nil, fmt.Errorf("删除 favicon 记录[%s]: %w", f.Host, err)
		}
	}
	return victims, nil
}

// ListFavicons 列出全部缓存记录，用于恢复出厂设置时清理磁盘文件。
func (s *Store) ListFavicons(ctx context.Context) ([]Favicon, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT host, file, bytes, status, attempts, fetched_at FROM favicons`)
	if err != nil {
		return nil, fmt.Errorf("列出 favicon: %w", err)
	}
	defer rows.Close()

	var out []Favicon
	for rows.Next() {
		var f Favicon
		if err := rows.Scan(&f.Host, &f.File, &f.Bytes, &f.Status, &f.Attempts, &f.FetchedAt); err != nil {
			return nil, fmt.Errorf("遍历 favicon: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ClearFavicons 清空全部图标缓存记录，返回被清掉的记录（调用方负责删磁盘文件）。
// 「刷新所有图标」用：先整库清空，之后的请求会重新去站点抓一遍。
//
// 必须先读完记录并关掉 rows 再 DELETE —— 连接池只有一条连接时，
// rows 还开着就写会永远等不到连接。
func (s *Store) ClearFavicons(ctx context.Context) ([]Favicon, error) {
	all, err := s.ListFavicons(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM favicons`); err != nil {
		return nil, fmt.Errorf("清空 favicon 记录: %w", err)
	}
	return all, nil
}
