package store

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"
)

// TreeNode 是导入导出用的内存书签树节点。
// 根节点本身不代表任何文件夹，它的 Children 就是根层内容。
type TreeNode struct {
	IsFolder  bool
	Name      string // 文件夹名或书签标题
	URL       string // 仅书签
	SourceRef string // 同步来源的节点 id（浏览器书签节点 id），无来源时为空
	Children  []*TreeNode
}

// Stats 是书签树规模统计。
type Stats struct {
	Folders int
	Links   int
}

// CountAll 统计当前未删除的文件夹数与书签数。
func (s *Store) CountAll(ctx context.Context) (Stats, error) {
	var st Stats
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM folders WHERE deleted_at IS NULL`).Scan(&st.Folders); err != nil {
		return st, fmt.Errorf("统计文件夹: %w", err)
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM links WHERE deleted_at IS NULL`).Scan(&st.Links); err != nil {
		return st, fmt.Errorf("统计书签: %w", err)
	}
	return st, nil
}

// treeEntry 是组装书签树时的中间条目。
type treeEntry struct {
	id    int64 // 文件夹的自增 id；书签为 0
	order int
	node  *TreeNode
}

// ExportTree 把整棵未删除的书签树读进内存，顺序与图标墙一致。
// 备份导出（写 Netscape HTML）用它。
func (s *Store) ExportTree(ctx context.Context) (*TreeNode, error) {
	children := make(map[int64][]treeEntry)

	frows, err := s.db.QueryContext(ctx,
		`SELECT id, parent_id, name, sort_order, source_ref FROM folders WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("读取文件夹: %w", err)
	}
	for frows.Next() {
		var (
			id     int64
			parent sql.NullInt64
			name   string
			order  int
			ref    sql.NullString
		)
		if err := frows.Scan(&id, &parent, &name, &order, &ref); err != nil {
			frows.Close()
			return nil, fmt.Errorf("读取文件夹: %w", err)
		}
		node := &TreeNode{IsFolder: true, Name: name, SourceRef: ref.String}
		key := int64(0)
		if parent.Valid {
			key = parent.Int64
		}
		children[key] = append(children[key], treeEntry{id: id, order: order, node: node})
	}
	if err := frows.Err(); err != nil {
		frows.Close()
		return nil, fmt.Errorf("遍历文件夹: %w", err)
	}
	frows.Close()

	lrows, err := s.db.QueryContext(ctx,
		`SELECT folder_id, title, url, sort_order, source_ref FROM links WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("读取书签: %w", err)
	}
	for lrows.Next() {
		var (
			folderID sql.NullInt64
			title    string
			url      string
			order    int
			ref      sql.NullString
		)
		if err := lrows.Scan(&folderID, &title, &url, &order, &ref); err != nil {
			lrows.Close()
			return nil, fmt.Errorf("读取书签: %w", err)
		}
		node := &TreeNode{Name: title, URL: url, SourceRef: ref.String}
		key := int64(0)
		if folderID.Valid {
			key = folderID.Int64
		}
		children[key] = append(children[key], treeEntry{order: order, node: node})
	}
	if err := lrows.Err(); err != nil {
		lrows.Close()
		return nil, fmt.Errorf("遍历书签: %w", err)
	}
	lrows.Close()

	root := &TreeNode{IsFolder: true}
	root.Children = assemble(children, 0, 0)
	return root, nil
}

// assemble 按 sort_order 把某一层的条目排好，文件夹递归挂上自己的子层。
func assemble(children map[int64][]treeEntry, parentID int64, depth int) []*TreeNode {
	if depth > maxDepth {
		return nil
	}
	list := children[parentID]
	sort.SliceStable(list, func(i, j int) bool { return list[i].order < list[j].order })
	out := make([]*TreeNode, 0, len(list))
	for _, e := range list {
		if e.node.IsFolder {
			e.node.Children = assemble(children, e.id, depth+1)
		}
		out = append(out, e.node)
	}
	return out
}

// ReplaceAll 用给定书签树整体替换现有数据：先把现有内容全部软删除，再按树写入。
// 整个过程在一个事务里，要么全成功要么全回滚。root 为 nil 视为空树（清空数据）。
//
// 写入时 folders 与 links 共用同一个父级下的 sort_order 计数器，
// 因此导入文件里文件夹与书签的交错顺序原样保留。
func (s *Store) ReplaceAll(ctx context.Context, root *TreeNode) (Stats, error) {
	var st Stats

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return st, fmt.Errorf("开启事务: %w", err)
	}
	defer tx.Rollback()

	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx,
		`UPDATE links SET deleted_at = ?, updated_at = ? WHERE deleted_at IS NULL`, now, now); err != nil {
		return st, fmt.Errorf("清空书签: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE folders SET deleted_at = ?, updated_at = ? WHERE deleted_at IS NULL`, now, now); err != nil {
		return st, fmt.Errorf("清空文件夹: %w", err)
	}

	var nodes []*TreeNode
	if root != nil {
		nodes = root.Children
	}
	counter := make(map[int64]int)
	if err := insertNodes(ctx, tx, nodes, 0, counter, now, &st); err != nil {
		return st, err
	}

	if err := tx.Commit(); err != nil {
		return st, fmt.Errorf("提交事务: %w", err)
	}
	return st, nil
}

// insertNodes 递归写入一层节点。parentID 为 0 表示根层（写入 NULL）。
func insertNodes(ctx context.Context, tx *sql.Tx, nodes []*TreeNode, parentID int64,
	counter map[int64]int, now int64, st *Stats) error {

	var parent any
	if parentID != 0 {
		parent = parentID
	}

	for _, n := range nodes {
		if n == nil {
			continue
		}
		order := counter[parentID]
		counter[parentID] = order + 1

		uid, err := newUID()
		if err != nil {
			return err
		}

		if !n.IsFolder {
			if n.URL == "" {
				continue // 没有网址的条目没有意义，跳过但仍占用序号
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO links(uid, folder_id, title, url, sort_order, created_at, updated_at)
				 VALUES(?, ?, ?, ?, ?, ?, ?)`,
				uid, parent, n.Name, n.URL, order, now, now); err != nil {
				return fmt.Errorf("写入书签 %q: %w", n.Name, err)
			}
			st.Links++
			continue
		}

		res, err := tx.ExecContext(ctx,
			`INSERT INTO folders(uid, parent_id, name, sort_order, created_at, updated_at)
			 VALUES(?, ?, ?, ?, ?, ?)`,
			uid, parent, n.Name, order, now, now)
		if err != nil {
			return fmt.Errorf("写入文件夹 %q: %w", n.Name, err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return fmt.Errorf("读取新文件夹 id: %w", err)
		}
		st.Folders++

		if err := insertNodes(ctx, tx, n.Children, id, counter, now, st); err != nil {
			return err
		}
	}
	return nil
}
