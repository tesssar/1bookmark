package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

// 编辑模式撤销用的整树快照。
//
// 「取消」按钮的语义是 Apple HIG 里的 Cancel：撤销本次进入编辑模式后的所有改动
// （新建 / 改名 / 移动 / 删除 / 排序），回到进入编辑模式之前的状态。
//
// 实现方式是进入编辑模式时给整棵树拍一份快照，取消时用快照把树原样恢复回去。
// 快照保留原始 uid —— 撤销之后书签的对外标识不变，将来接浏览器插件同步时
// 不会因为一次撤销就把所有 uid 都换掉。

// SnapshotNode 是快照里的一个节点。
type SnapshotNode struct {
	UID      string          `json:"uid"`
	IsFolder bool            `json:"folder"`
	Name     string          `json:"name"`
	URL      string          `json:"url,omitempty"`
	Created  int64           `json:"created,omitempty"`
	Children []*SnapshotNode `json:"children,omitempty"`
}

// snapEntry 是组装快照时的中间条目。
type snapEntry struct {
	id    int64
	order int
	node  *SnapshotNode
}

// ExportSnapshot 导出整棵未删除的书签树（含 uid 与创建时间），用于编辑模式撤销。
func (s *Store) ExportSnapshot(ctx context.Context) (*SnapshotNode, error) {
	children := map[int64][]snapEntry{}

	frows, err := s.db.QueryContext(ctx,
		`SELECT id, parent_id, uid, name, sort_order, created_at
		 FROM folders WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("读取文件夹: %w", err)
	}
	for frows.Next() {
		var (
			id      int64
			parent  sql.NullInt64
			uid     string
			name    string
			order   int
			created int64
		)
		if err := frows.Scan(&id, &parent, &uid, &name, &order, &created); err != nil {
			frows.Close()
			return nil, fmt.Errorf("读取文件夹: %w", err)
		}
		key := int64(0)
		if parent.Valid {
			key = parent.Int64
		}
		children[key] = append(children[key], snapEntry{id: id, order: order,
			node: &SnapshotNode{UID: uid, IsFolder: true, Name: name, Created: created}})
	}
	if err := frows.Err(); err != nil {
		frows.Close()
		return nil, fmt.Errorf("遍历文件夹: %w", err)
	}
	frows.Close()

	lrows, err := s.db.QueryContext(ctx,
		`SELECT folder_id, uid, title, url, sort_order, created_at
		 FROM links WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("读取书签: %w", err)
	}
	for lrows.Next() {
		var (
			folder  sql.NullInt64
			uid     string
			title   string
			url     string
			order   int
			created int64
		)
		if err := lrows.Scan(&folder, &uid, &title, &url, &order, &created); err != nil {
			lrows.Close()
			return nil, fmt.Errorf("读取书签: %w", err)
		}
		key := int64(0)
		if folder.Valid {
			key = folder.Int64
		}
		children[key] = append(children[key], snapEntry{order: order,
			node: &SnapshotNode{UID: uid, Name: title, URL: url, Created: created}})
	}
	if err := lrows.Err(); err != nil {
		lrows.Close()
		return nil, fmt.Errorf("遍历书签: %w", err)
	}
	lrows.Close()

	root := &SnapshotNode{IsFolder: true}
	root.Children = assembleSnapshots(children, 0, 0)
	return root, nil
}

// assembleSnapshots 按 sort_order 把某一层的条目排好，文件夹递归挂上自己的子层。
func assembleSnapshots(children map[int64][]snapEntry, parentID int64, depth int) []*SnapshotNode {
	if depth > maxDepth {
		return nil
	}
	list := children[parentID]
	sort.SliceStable(list, func(i, j int) bool { return list[i].order < list[j].order })
	out := make([]*SnapshotNode, 0, len(list))
	for _, e := range list {
		if e.node.IsFolder {
			e.node.Children = assembleSnapshots(children, e.id, depth+1)
		}
		out = append(out, e.node)
	}
	return out
}

// RestoreSnapshot 把整棵树恢复成快照的样子。
//
// 做法是在一个事务里把现有的 folders / links 全部清空，再按快照原样写回去。
// 整棵重建比「逐条改回去」省心得多，而且能保证顺序、层级、名称、网址
// 全部精确回到快照那一刻；uid 与创建时间都保持原样。
//
// 删除顺序有讲究：先删书签，再把文件夹的父子引用摘掉，最后删文件夹 ——
// 外键是开着的，反过来删会撞上约束。
func (s *Store) RestoreSnapshot(ctx context.Context, root *SnapshotNode) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开启事务: %w", err)
	}
	defer tx.Rollback()

	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `DELETE FROM links`); err != nil {
		return fmt.Errorf("清空书签: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE folders SET parent_id = NULL`); err != nil {
		return fmt.Errorf("解除文件夹父子关系: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM folders`); err != nil {
		return fmt.Errorf("清空文件夹: %w", err)
	}

	var nodes []*SnapshotNode
	if root != nil {
		nodes = root.Children
	}
	if err := insertSnapshot(ctx, tx, nodes, 0, now); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交事务: %w", err)
	}
	return nil
}

// insertSnapshot 递归写入一层快照节点。
func insertSnapshot(ctx context.Context, tx *sql.Tx, nodes []*SnapshotNode, parentID int64, now int64) error {
	var parent any
	if parentID != 0 {
		parent = parentID
	}

	order := 0
	for _, n := range nodes {
		if n == nil {
			continue
		}
		cur := order
		order++

		created := n.Created
		if created == 0 {
			created = now
		}

		if !n.IsFolder {
			if n.URL == "" {
				continue // 没有网址的条目没有意义，跳过但仍占用序号
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO links(uid, folder_id, title, url, sort_order, created_at, updated_at)
				 VALUES(?, ?, ?, ?, ?, ?, ?)`,
				n.UID, parent, n.Name, n.URL, cur, created, now); err != nil {
				return fmt.Errorf("恢复书签 %q: %w", n.Name, err)
			}
			continue
		}

		res, err := tx.ExecContext(ctx,
			`INSERT INTO folders(uid, parent_id, name, sort_order, created_at, updated_at)
			 VALUES(?, ?, ?, ?, ?, ?)`,
			n.UID, parent, n.Name, cur, created, now)
		if err != nil {
			return fmt.Errorf("恢复文件夹 %q: %w", n.Name, err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return fmt.Errorf("读取新文件夹 id: %w", err)
		}
		if err := insertSnapshot(ctx, tx, n.Children, id, now); err != nil {
			return err
		}
	}
	return nil
}

// ---------- 编辑会话快照的持久化 ----------

// SaveEditSnapshot 存下某次编辑会话的整树快照。
// 按会话令牌（哈希后）存，同一个会话反复进出编辑模式复用同一份快照。
func (s *Store) SaveEditSnapshot(ctx context.Context, token, payload string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO edit_snapshots(token_hash, created_at, payload) VALUES(?, ?, ?)
		 ON CONFLICT(token_hash) DO UPDATE SET created_at = excluded.created_at,
		                                         payload    = excluded.payload`,
		hashToken(token), time.Now().UnixMilli(), payload)
	if err != nil {
		return fmt.Errorf("写入编辑快照: %w", err)
	}
	return nil
}

// LoadEditSnapshot 读出某次编辑会话的快照。
// 返回值依次是：快照内容、拍摄时间、是否存在。
func (s *Store) LoadEditSnapshot(ctx context.Context, token string) (string, int64, bool, error) {
	if token == "" {
		return "", 0, false, nil
	}
	var (
		payload string
		created int64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT payload, created_at FROM edit_snapshots WHERE token_hash = ?`,
		hashToken(token)).Scan(&payload, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, fmt.Errorf("读取编辑快照: %w", err)
	}
	return payload, created, true, nil
}

// DeleteEditSnapshot 删掉编辑快照（点「完成」时调用；「取消」恢复完之后也删）。
func (s *Store) DeleteEditSnapshot(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM edit_snapshots WHERE token_hash = ?`, hashToken(token)); err != nil {
		return fmt.Errorf("删除编辑快照: %w", err)
	}
	return nil
}

// MarshalSnapshot 把快照树序列化成 JSON。
func MarshalSnapshot(root *SnapshotNode) (string, error) {
	raw, err := json.Marshal(root)
	if err != nil {
		return "", fmt.Errorf("序列化编辑快照: %w", err)
	}
	return string(raw), nil
}

// UnmarshalSnapshot 解析快照 JSON。
func UnmarshalSnapshot(payload string) (*SnapshotNode, error) {
	var root SnapshotNode
	if err := json.Unmarshal([]byte(payload), &root); err != nil {
		return nil, fmt.Errorf("解析编辑快照: %w", err)
	}
	return &root, nil
}
