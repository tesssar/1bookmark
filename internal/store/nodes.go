package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Kind 区分图标墙上的格子类型。
type Kind string

const (
	KindFolder Kind = "folder"
	KindLink   Kind = "link"
)

// Child 是图标墙上的一个格子。
type Child struct {
	Kind  Kind
	UID   string
	Name  string // 文件夹名或书签标题
	URL   string // 仅书签
	Count int    // 仅文件夹：子树内书签总数（含子层）
}

// Crumb 是面包屑的一段。
type Crumb struct {
	UID  string
	Name string
}

// Hit 是一条搜索结果。
type Hit struct {
	UID   string
	Title string
	URL   string
	Path  string // 所在文件夹路径，如「书签栏 / 常用 / 工具」；根层为空串
}

// maxDepth 是向上回溯的层数上限，防止数据异常时死循环。
const maxDepth = 64

// folderIDByUID 按 uid 取未删除文件夹的自增 id。
func (s *Store) folderIDByUID(ctx context.Context, uid string) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id FROM folders WHERE uid = ? AND deleted_at IS NULL`, uid).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("查询文件夹: %w", err)
	}
	return id, nil
}

// parentCond 生成父级过滤条件。根层用 IS NULL，非根层用占位符。
func parentCond(col string, hasParent bool) string {
	if hasParent {
		return col + " = ?"
	}
	return col + " IS NULL"
}

// Children 返回某个文件夹下的直接子项，文件夹与书签按 sort_order 混排。
// parentUID 为空串表示根层。文件夹不存在时返回 ErrNotFound。
func (s *Store) Children(ctx context.Context, parentUID string) ([]Child, error) {
	var parentID int64
	hasParent := parentUID != ""
	if hasParent {
		id, err := s.folderIDByUID(ctx, parentUID)
		if err != nil {
			return nil, err
		}
		parentID = id
	}

	var args []any
	if hasParent {
		args = []any{parentID, parentID}
	}
	query := fmt.Sprintf(`
		SELECT 'folder', id, uid, name, '', sort_order FROM folders
		WHERE %s AND deleted_at IS NULL
		UNION ALL
		SELECT 'link', id, uid, title, url, sort_order FROM links
		WHERE %s AND deleted_at IS NULL
		ORDER BY sort_order`,
		parentCond("parent_id", hasParent), parentCond("folder_id", hasParent))

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("列出子项: %w", err)
	}
	defer rows.Close()

	var out []Child
	folderPos := make(map[int64]int)
	for rows.Next() {
		var (
			kind  string
			id    int64
			c     Child
			url   string
			order int
		)
		if err := rows.Scan(&kind, &id, &c.UID, &c.Name, &url, &order); err != nil {
			return nil, fmt.Errorf("读取子项: %w", err)
		}
		c.Kind = Kind(kind)
		c.URL = url
		if c.Kind == KindFolder {
			folderPos[id] = len(out)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历子项: %w", err)
	}
	if len(folderPos) == 0 {
		return out, nil
	}

	counts, err := s.subtreeLinkCounts(ctx, parentID, hasParent)
	if err != nil {
		return nil, err
	}
	for id, pos := range folderPos {
		out[pos].Count = counts[id]
	}
	return out, nil
}

// subtreeLinkCounts 统计当前层每个文件夹子树内的书签数（含所有子层）。
func (s *Store) subtreeLinkCounts(ctx context.Context, parentID int64, hasParent bool) (map[int64]int, error) {
	var args []any
	if hasParent {
		args = []any{parentID}
	}
	query := fmt.Sprintf(`
		WITH RECURSIVE tree(id, root) AS (
			SELECT id, id FROM folders WHERE %s AND deleted_at IS NULL
			UNION ALL
			SELECT f.id, t.root FROM folders f JOIN tree t ON f.parent_id = t.id
			WHERE f.deleted_at IS NULL
		)
		SELECT t.root, COUNT(l.id) FROM tree t
		LEFT JOIN links l ON l.folder_id = t.id AND l.deleted_at IS NULL
		GROUP BY t.root`, parentCond("parent_id", hasParent))

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("统计文件夹书签数: %w", err)
	}
	defer rows.Close()

	counts := make(map[int64]int)
	for rows.Next() {
		var root int64
		var n int
		if err := rows.Scan(&root, &n); err != nil {
			return nil, fmt.Errorf("读取统计: %w", err)
		}
		counts[root] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历统计: %w", err)
	}
	return counts, nil
}

// Breadcrumb 返回从根层到指定文件夹的路径（含自身）。uid 为空串时返回空切片。
func (s *Store) Breadcrumb(ctx context.Context, uid string) ([]Crumb, error) {
	var chain []Crumb
	current := uid
	for depth := 0; current != "" && depth < maxDepth; depth++ {
		var (
			name      string
			parentUID sql.NullString
		)
		err := s.db.QueryRowContext(ctx, `
			SELECT f.name, p.uid
			FROM folders f
			LEFT JOIN folders p ON p.id = f.parent_id AND p.deleted_at IS NULL
			WHERE f.uid = ? AND f.deleted_at IS NULL`, current).Scan(&name, &parentUID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("查询面包屑: %w", err)
		}
		chain = append(chain, Crumb{UID: current, Name: name})
		if !parentUID.Valid {
			break
		}
		current = parentUID.String
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain, nil
}

// Search 按标题与网址做不区分大小写的包含匹配。
// q 为空返回空结果；limit<=0 时取默认 200。
func (s *Store) Search(ctx context.Context, q string, limit int) ([]Hit, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, nil
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	like := "%" + escapeLike(strings.ToLower(q)) + "%"

	rows, err := s.db.QueryContext(ctx, `
		SELECT uid, title, url, folder_id FROM links
		WHERE deleted_at IS NULL
		  AND (lower(title) LIKE ? ESCAPE '\' OR lower(url) LIKE ? ESCAPE '\')
		ORDER BY title
		LIMIT ?`, like, like, limit)
	if err != nil {
		return nil, fmt.Errorf("搜索: %w", err)
	}
	defer rows.Close()

	var hits []Hit
	var folderIDs []sql.NullInt64
	for rows.Next() {
		var (
			h        Hit
			folderID sql.NullInt64
		)
		if err := rows.Scan(&h.UID, &h.Title, &h.URL, &folderID); err != nil {
			return nil, fmt.Errorf("读取搜索结果: %w", err)
		}
		hits = append(hits, h)
		folderIDs = append(folderIDs, folderID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历搜索结果: %w", err)
	}
	if len(hits) == 0 {
		return nil, nil
	}

	idx, err := s.folderIndex(ctx)
	if err != nil {
		return nil, err
	}
	for i := range hits {
		if folderIDs[i].Valid {
			hits[i].Path = idx.path(folderIDs[i].Int64)
		}
	}
	return hits, nil
}

// escapeLike 转义 LIKE 里的通配符，避免用户输入的 % 和 _ 改变语义。
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

type folderRef struct {
	name   string
	parent sql.NullInt64
}

type folderIndex map[int64]folderRef

func (s *Store) folderIndex(ctx context.Context) (folderIndex, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, parent_id FROM folders WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("加载文件夹索引: %w", err)
	}
	defer rows.Close()

	idx := make(folderIndex)
	for rows.Next() {
		var (
			id  int64
			ref folderRef
		)
		if err := rows.Scan(&id, &ref.name, &ref.parent); err != nil {
			return nil, fmt.Errorf("读取文件夹索引: %w", err)
		}
		idx[id] = ref
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历文件夹索引: %w", err)
	}
	return idx, nil
}

// path 拼出文件夹的完整路径，层与层之间用 " / " 连接。
func (idx folderIndex) path(id int64) string {
	var parts []string
	for depth := 0; depth < maxDepth; depth++ {
		ref, ok := idx[id]
		if !ok {
			break
		}
		parts = append(parts, ref.name)
		if !ref.parent.Valid {
			break
		}
		id = ref.parent.Int64
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, " / ")
}

// SoftDeleteFolder 软删除指定文件夹及其全部子孙（文件夹与书签一起）。
func (s *Store) SoftDeleteFolder(ctx context.Context, uid string) error {
	rootID, err := s.folderIDByUID(ctx, uid)
	if err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开启事务: %w", err)
	}
	defer tx.Rollback()

	ids, err := subtreeIDs(ctx, tx, rootID)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	ph := placeholders(len(ids))
	args := make([]any, 0, len(ids)+2)
	args = append(args, now, now)
	for _, id := range ids {
		args = append(args, id)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE links SET deleted_at = ?, updated_at = ?
		 WHERE folder_id IN (`+ph+`) AND deleted_at IS NULL`, args...); err != nil {
		return fmt.Errorf("软删除书签: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE folders SET deleted_at = ?, updated_at = ?
		 WHERE id IN (`+ph+`) AND deleted_at IS NULL`, args...); err != nil {
		return fmt.Errorf("软删除文件夹: %w", err)
	}
	return tx.Commit()
}

// subtreeIDs 查出指定文件夹及其所有未删除子孙的 id。
func subtreeIDs(ctx context.Context, tx *sql.Tx, rootID int64) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `
		WITH RECURSIVE sub(id) AS (
			SELECT ?
			UNION ALL
			SELECT f.id FROM folders f JOIN sub s ON f.parent_id = s.id
			WHERE f.deleted_at IS NULL
		)
		SELECT id FROM sub`, rootID)
	if err != nil {
		return nil, fmt.Errorf("查询子树: %w", err)
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("读取子树: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历子树: %w", err)
	}
	return ids, nil
}

// placeholders 生成 n 个逗号分隔的占位符。
func placeholders(n int) string {
	if n <= 0 {
		return "NULL"
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
