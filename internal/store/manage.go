package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 管理操作（设置页的书签管理界面）用到的写接口。
// 所有写操作都刷新 updated_at，为后续 Chrome 插件增量同步留判据。

// ErrInvalidMove 表示移动目标不合法：把文件夹移进它自己或它的子层。
var ErrInvalidMove = errors.New("store: 不能把文件夹移动到它自己或它的子层里")

// ErrOrderMismatch 表示传入的排序列表与该层实际内容对不上。
var ErrOrderMismatch = errors.New("store: 排序列表与当前这一层的内容不一致")

// FolderOption 是「移动到」选择器里的一项。
type FolderOption struct {
	UID  string
	Path string
}

// queryer 抽象 *sql.DB 与 *sql.Tx 的公共查询能力。
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// NodeKind 判断 uid 指向未删除的文件夹还是书签。
func (s *Store) NodeKind(ctx context.Context, uid string) (Kind, error) {
	return nodeKind(ctx, s.db, uid)
}

func nodeKind(ctx context.Context, q queryer, uid string) (Kind, error) {
	var one int
	err := q.QueryRowContext(ctx,
		`SELECT 1 FROM folders WHERE uid = ? AND deleted_at IS NULL`, uid).Scan(&one)
	if err == nil {
		return KindFolder, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("查询文件夹: %w", err)
	}
	err = q.QueryRowContext(ctx,
		`SELECT 1 FROM links WHERE uid = ? AND deleted_at IS NULL`, uid).Scan(&one)
	if err == nil {
		return KindLink, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return "", fmt.Errorf("查询书签: %w", err)
}

// nodeID 取节点的自增 id。
func nodeID(ctx context.Context, q queryer, uid string, kind Kind) (int64, error) {
	table := "links"
	if kind == KindFolder {
		table = "folders"
	}
	var id int64
	err := q.QueryRowContext(ctx,
		`SELECT id FROM `+table+` WHERE uid = ? AND deleted_at IS NULL`, uid).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("查询节点 id: %w", err)
	}
	return id, nil
}

// parentIDOf 把父级 uid 换成自增 id；空串表示根层，返回 0。
func parentIDOf(ctx context.Context, q queryer, uid string) (int64, error) {
	if uid == "" {
		return 0, nil
	}
	var id int64
	err := q.QueryRowContext(ctx,
		`SELECT id FROM folders WHERE uid = ? AND deleted_at IS NULL`, uid).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("查询父文件夹: %w", err)
	}
	return id, nil
}

// parentValue 把父级 id 换成可写入的 NULL 或整数。
func parentValue(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// nextOrder 取某一层下一个可用的 sort_order（两层表共用同一套序号）。
func nextOrder(ctx context.Context, q queryer, parentID int64) (int, error) {
	hasParent := parentID != 0
	var args []any
	if hasParent {
		args = []any{parentID, parentID}
	}
	query := fmt.Sprintf(`
		SELECT COALESCE(MAX(sort_order), -1) + 1 FROM (
			SELECT sort_order FROM folders WHERE %s AND deleted_at IS NULL
			UNION ALL
			SELECT sort_order FROM links   WHERE %s AND deleted_at IS NULL
		)`, parentCond("parent_id", hasParent), parentCond("folder_id", hasParent))

	var n int
	if err := q.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("计算下一个序号: %w", err)
	}
	return n, nil
}

// Rename 改文件夹名或书签标题。
func (s *Store) Rename(ctx context.Context, uid, name string) error {
	kind, err := s.NodeKind(ctx, uid)
	if err != nil {
		return err
	}
	table, col := "links", "title"
	if kind == KindFolder {
		table, col = "folders", "name"
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE `+table+` SET `+col+` = ?, updated_at = ?
		 WHERE uid = ? AND deleted_at IS NULL`,
		name, time.Now().UnixMilli(), uid)
	if err != nil {
		return fmt.Errorf("重命名: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("重命名: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateLink 同时改书签的标题与网址。
func (s *Store) UpdateLink(ctx context.Context, uid, title, url string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE links SET title = ?, url = ?, updated_at = ?
		 WHERE uid = ? AND deleted_at IS NULL`,
		title, url, time.Now().UnixMilli(), uid)
	if err != nil {
		return fmt.Errorf("修改书签: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("修改书签: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// CreateFolder 在指定文件夹（或根层）末尾新建文件夹，返回新 uid。
func (s *Store) CreateFolder(ctx context.Context, parentUID, name string) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("开启事务: %w", err)
	}
	defer tx.Rollback()

	parentID, err := parentIDOf(ctx, tx, parentUID)
	if err != nil {
		return "", err
	}
	order, err := nextOrder(ctx, tx, parentID)
	if err != nil {
		return "", err
	}
	uid, err := newUID()
	if err != nil {
		return "", err
	}
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO folders(uid, parent_id, name, sort_order, created_at, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?)`,
		uid, parentValue(parentID), name, order, now, now); err != nil {
		return "", fmt.Errorf("新建文件夹: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("提交事务: %w", err)
	}
	return uid, nil
}

// CreateLink 在指定文件夹（或根层）末尾新建书签，返回新 uid。
func (s *Store) CreateLink(ctx context.Context, parentUID, title, url string) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("开启事务: %w", err)
	}
	defer tx.Rollback()

	parentID, err := parentIDOf(ctx, tx, parentUID)
	if err != nil {
		return "", err
	}
	order, err := nextOrder(ctx, tx, parentID)
	if err != nil {
		return "", err
	}
	uid, err := newUID()
	if err != nil {
		return "", err
	}
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO links(uid, folder_id, title, url, sort_order, created_at, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?)`,
		uid, parentValue(parentID), title, url, order, now, now); err != nil {
		return "", fmt.Errorf("新建书签: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("提交事务: %w", err)
	}
	return uid, nil
}

// Delete 软删除一批节点，文件夹连同整棵子树。已删除的 uid 直接跳过。返回实际删除的记录数。
func (s *Store) Delete(ctx context.Context, uids []string) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("开启事务: %w", err)
	}
	defer tx.Rollback()

	total, err := deleteInTx(ctx, tx, uids)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("提交事务: %w", err)
	}
	return total, nil
}

func deleteInTx(ctx context.Context, tx *sql.Tx, uids []string) (int, error) {
	total := 0
	for _, uid := range uids {
		kind, err := nodeKind(ctx, tx, uid)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return 0, err
		}
		now := time.Now().UnixMilli()

		if kind == KindLink {
			res, err := tx.ExecContext(ctx,
				`UPDATE links SET deleted_at = ?, updated_at = ?
				 WHERE uid = ? AND deleted_at IS NULL`, now, now, uid)
			if err != nil {
				return 0, fmt.Errorf("删除书签: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return 0, fmt.Errorf("删除书签: %w", err)
			}
			total += int(n)
			continue
		}

		rootID, err := nodeID(ctx, tx, uid, KindFolder)
		if err != nil {
			return 0, err
		}
		ids, err := subtreeIDs(ctx, tx, rootID)
		if err != nil {
			return 0, err
		}
		ph := placeholders(len(ids))
		args := make([]any, 0, len(ids)+2)
		args = append(args, now, now)
		for _, id := range ids {
			args = append(args, id)
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE links SET deleted_at = ?, updated_at = ?
			 WHERE folder_id IN (`+ph+`) AND deleted_at IS NULL`, args...)
		if err != nil {
			return 0, fmt.Errorf("删除文件夹下的书签: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("删除文件夹下的书签: %w", err)
		}
		total += int(n)

		res, err = tx.ExecContext(ctx,
			`UPDATE folders SET deleted_at = ?, updated_at = ?
			 WHERE id IN (`+ph+`) AND deleted_at IS NULL`, args...)
		if err != nil {
			return 0, fmt.Errorf("删除文件夹: %w", err)
		}
		n, err = res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("删除文件夹: %w", err)
		}
		total += int(n)
	}
	return total, nil
}

// layerNodes 读出某一层的全部未删除节点（uid 与类型）。
func layerNodes(ctx context.Context, q queryer, parentID int64) (map[string]Kind, error) {
	hasParent := parentID != 0
	var args []any
	if hasParent {
		args = []any{parentID, parentID}
	}
	query := fmt.Sprintf(`
		SELECT uid, 'folder' FROM folders WHERE %s AND deleted_at IS NULL
		UNION ALL
		SELECT uid, 'link'   FROM links   WHERE %s AND deleted_at IS NULL`,
		parentCond("parent_id", hasParent), parentCond("folder_id", hasParent))

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("读取当前层: %w", err)
	}
	defer rows.Close()

	out := make(map[string]Kind)
	for rows.Next() {
		var uid, kind string
		if err := rows.Scan(&uid, &kind); err != nil {
			return nil, fmt.Errorf("读取当前层: %w", err)
		}
		out[uid] = Kind(kind)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历当前层: %w", err)
	}
	return out, nil
}

// Reorder 按给定顺序重排某一层。uids 必须恰好覆盖该层全部节点，多一个少一个都拒绝。
func (s *Store) Reorder(ctx context.Context, parentUID string, uids []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开启事务: %w", err)
	}
	defer tx.Rollback()

	parentID, err := parentIDOf(ctx, tx, parentUID)
	if err != nil {
		return err
	}
	current, err := layerNodes(ctx, tx, parentID)
	if err != nil {
		return err
	}
	if len(uids) != len(current) {
		return ErrOrderMismatch
	}
	seen := make(map[string]bool, len(uids))
	for _, uid := range uids {
		if _, ok := current[uid]; !ok {
			return ErrOrderMismatch
		}
		if seen[uid] {
			return ErrOrderMismatch
		}
		seen[uid] = true
	}

	now := time.Now().UnixMilli()
	for i, uid := range uids {
		table := "links"
		if current[uid] == KindFolder {
			table = "folders"
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE `+table+` SET sort_order = ?, updated_at = ?
			 WHERE uid = ? AND deleted_at IS NULL`, i, now, uid); err != nil {
			return fmt.Errorf("写入新顺序: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交事务: %w", err)
	}
	return nil
}

// Move 把一批节点移到目标文件夹（或根层）末尾。
// 文件夹不能移进自己或自己的子层，遇到这种目标直接报错，整批都不动。
func (s *Store) Move(ctx context.Context, uids []string, targetUID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开启事务: %w", err)
	}
	defer tx.Rollback()

	targetID, err := parentIDOf(ctx, tx, targetUID)
	if err != nil {
		return err
	}
	order, err := nextOrder(ctx, tx, targetID)
	if err != nil {
		return err
	}

	for _, uid := range uids {
		kind, err := nodeKind(ctx, tx, uid)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		id, err := nodeID(ctx, tx, uid, kind)
		if err != nil {
			return err
		}
		now := time.Now().UnixMilli()

		if kind == KindFolder {
			if targetID != 0 {
				sub, err := subtreeIDs(ctx, tx, id)
				if err != nil {
					return err
				}
				for _, sid := range sub {
					if sid == targetID {
						return ErrInvalidMove
					}
				}
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE folders SET parent_id = ?, sort_order = ?, updated_at = ?
				 WHERE id = ? AND deleted_at IS NULL`,
				parentValue(targetID), order, now, id); err != nil {
				return fmt.Errorf("移动文件夹: %w", err)
			}
		} else {
			if _, err := tx.ExecContext(ctx,
				`UPDATE links SET folder_id = ?, sort_order = ?, updated_at = ?
				 WHERE id = ? AND deleted_at IS NULL`,
				parentValue(targetID), order, now, id); err != nil {
				return fmt.Errorf("移动书签: %w", err)
			}
		}
		order++
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交事务: %w", err)
	}
	return nil
}

// FolderOptions 列出可作为移动目标的文件夹（带完整路径）。
// exclude 里的文件夹及其子层会被排除，避免选到非法目标。
func (s *Store) FolderOptions(ctx context.Context, exclude []string) ([]FolderOption, error) {
	blocked := make(map[int64]bool)
	for _, uid := range exclude {
		kind, err := nodeKind(ctx, s.db, uid)
		if errors.Is(err, ErrNotFound) || (err == nil && kind != KindFolder) {
			continue
		}
		if err != nil {
			return nil, err
		}
		id, err := nodeID(ctx, s.db, uid, KindFolder)
		if err != nil {
			return nil, err
		}
		ids, err := subtreeIDs(ctx, s.db, id)
		if err != nil {
			return nil, err
		}
		for _, sid := range ids {
			blocked[sid] = true
		}
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT id, uid FROM folders WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("读取文件夹列表: %w", err)
	}
	defer rows.Close()

	type entry struct{ id int64; uid string }
	var entries []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.id, &e.uid); err != nil {
			return nil, fmt.Errorf("读取文件夹列表: %w", err)
		}
		if blocked[e.id] {
			continue
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历文件夹列表: %w", err)
	}

	idx, err := s.folderIndex(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]FolderOption, 0, len(entries))
	for _, e := range entries {
		out = append(out, FolderOption{UID: e.uid, Path: idx.path(e.id)})
	}
	sortOptions(out)
	return out, nil
}

func sortOptions(opts []FolderOption) {
	// 按路径排序，父层自然排在子层前面，选择器里好找。
	for i := 1; i < len(opts); i++ {
		for j := i; j > 0 && strings.Compare(opts[j].Path, opts[j-1].Path) < 0; j-- {
			opts[j], opts[j-1] = opts[j-1], opts[j]
		}
	}
}
