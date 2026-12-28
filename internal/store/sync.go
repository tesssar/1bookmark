package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 本文件实现扩展 → 服务的单向同步数据层。
//
// 核心是「按 ref 对齐」：扩展推来的每个节点都带浏览器书签节点 id（source_ref），
// 服务端用它找对应行——找到就更新（顺带复活软删的行），找不到就新建，
// 本次没出现的活动行一律软删（deleted_at 墓碑）。这样 uid 保持稳定、顺序可保留，
// 且浏览器是唯一真相源：浏览器里删掉的，服务端也跟着进墓碑。
//
// 历史 HTML 导入的数据没有 source_ref，第一次同步会被当成「浏览器里不存在」而软删，
// 这是单向镜像的预期行为；覆盖前的整库备份由 web 层负责。

// SyncNode 是扩展推送的一个书签树节点。Ref 是浏览器书签节点 id。
type SyncNode struct {
	Ref      string      `json:"ref"`
	Title    string      `json:"title"`
	URL      string      `json:"url"`
	Folder   bool        `json:"folder"`
	Children []*SyncNode `json:"children,omitempty"`
}

// SyncStats 是一次同步的变更统计。Changed 表示有实际写入，web 层据此决定是否备份。
type SyncStats struct {
	Created int
	Updated int
	Deleted int
	Changed bool
}

// ErrEmptySyncTree 表示推来的树是空的。空树不做镜像（防止扩展权限异常时误清空全库）。
var ErrEmptySyncTree = errors.New("store: 同步树为空，拒绝清空")

// flatNode 是摊平后的节点，ParentRef 为浏览器父节点 id（空串表示根层）。
type flatNode struct {
	ref       string
	parentRef string
	title     string
	url       string
	folder    bool
	order     int
}

// flattenSync 把树按前序摊平，并在顶层应用 shell 拆解规则：
// 顶层文件夹名命中 skipNames 时本身不入树，它的子项提升到根层（与 HTML 导入一致）。
func flattenSync(roots []*SyncNode, skipNames []string) []flatNode {
	skip := make(map[string]bool, len(skipNames))
	for _, n := range skipNames {
		n = strings.ToLower(strings.TrimSpace(n))
		if n != "" {
			skip[n] = true
		}
	}
	var out []flatNode
	orders := make(map[string]int) // parentRef -> 下一个序号（文件夹与书签共用）

	var walk func(nodes []*SyncNode, parentRef string)
	walk = func(nodes []*SyncNode, parentRef string) {
		for _, n := range nodes {
			if n == nil || n.Ref == "" {
				continue
			}
			// 顶层的外壳文件夹：本身不落库，子项挂到它的父级（根层）。
			if parentRef == "" && n.Folder && skip[strings.ToLower(strings.TrimSpace(n.Title))] {
				walk(n.Children, parentRef)
				continue
			}
			order := orders[parentRef]
			orders[parentRef] = order + 1
			out = append(out, flatNode{
				ref: n.Ref, parentRef: parentRef, title: n.Title, url: n.URL,
				folder: n.Folder, order: order,
			})
			if n.Folder {
				walk(n.Children, n.Ref)
			}
		}
	}
	walk(roots, "")
	return out
}

type existingFolder struct {
	id      int64
	parent  sql.NullInt64
	name    string
	order   int
	deleted bool
}

type existingLink struct {
	id      int64
	folder  sql.NullInt64
	title   string
	url     string
	order   int
	deleted bool
}

type syncStatus uint8

const (
	syncUnchanged syncStatus = iota
	syncInserted
	syncUpdated
)

// SyncTree 用浏览器书签树镜像服务端数据。整个过程在一个事务里。
func (s *Store) SyncTree(ctx context.Context, roots []*SyncNode, skipNames []string) (SyncStats, error) {
	var st SyncStats
	flat := flattenSync(roots, skipNames)
	if len(flat) == 0 {
		return st, ErrEmptySyncTree
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return st, fmt.Errorf("开启事务: %w", err)
	}
	defer tx.Rollback()

	now := time.Now().UnixMilli()

	// 现有带 source_ref 的行（含软删的，便于按 ref 复活），按 ref 建索引。
	folderByRef, err := loadFoldersForSync(ctx, tx)
	if err != nil {
		return st, err
	}
	linkByRef, err := loadLinksForSync(ctx, tx)
	if err != nil {
		return st, err
	}

	// 本次开始时所有活动行的 id，收工后没被碰到的就是「浏览器里没有」，软删。
	activeFolderIDs, err := loadActiveIDs(ctx, tx, "folders")
	if err != nil {
		return st, err
	}
	activeLinkIDs, err := loadActiveIDs(ctx, tx, "links")
	if err != nil {
		return st, err
	}
	seenFolders := make(map[int64]bool, len(flat))
	seenLinks := make(map[int64]bool, len(flat))

	for _, n := range flat {
		parentID := int64(0) // 0 = 根层（写 NULL）
		if n.parentRef != "" {
			if p, ok := folderByRef[n.parentRef]; ok {
				parentID = p.id
			}
			// 父 ref 找不到（例如父层被拆解或顺序异常）：落到根层，不丢子节点。
		}

		if n.folder {
			status, id, err := upsertSyncFolder(ctx, tx, n, parentID, folderByRef, now)
			if err != nil {
				return st, err
			}
			seenFolders[id] = true
			switch status {
			case syncInserted:
				st.Created++
			case syncUpdated:
				st.Updated++
			}
			continue
		}

		if n.url == "" {
			continue // 没有网址的条目无意义（但仍占父级序号，已在摊平时计入）
		}
		status, id, err := upsertSyncLink(ctx, tx, n, parentID, linkByRef, now)
		if err != nil {
			return st, err
		}
		seenLinks[id] = true
		switch status {
		case syncInserted:
			st.Created++
		case syncUpdated:
			st.Updated++
		}
	}

	// 软删：本次没碰到的活动行。含历史 HTML 导入（source_ref IS NULL）的行——
	// 单向镜像里浏览器是唯一真相源，浏览器没有的就不该留。
	for id := range activeFolderIDs {
		if seenFolders[id] {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE folders SET deleted_at = ?, updated_at = ? WHERE id = ?`, now, now, id); err != nil {
			return st, fmt.Errorf("软删文件夹 %d: %w", id, err)
		}
		st.Deleted++
	}
	for id := range activeLinkIDs {
		if seenLinks[id] {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE links SET deleted_at = ?, updated_at = ? WHERE id = ?`, now, now, id); err != nil {
			return st, fmt.Errorf("软删书签 %d: %w", id, err)
		}
		st.Deleted++
	}

	if err := tx.Commit(); err != nil {
		return st, fmt.Errorf("提交事务: %w", err)
	}
	st.Changed = st.Created > 0 || st.Updated > 0 || st.Deleted > 0
	return st, nil
}

// loadActiveIDs 读出某张表里所有未删除行的 id。
func loadActiveIDs(ctx context.Context, tx *sql.Tx, table string) (map[int64]bool, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM `+table+` WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("读取活动行[%s]: %w", table, err)
	}
	defer rows.Close()
	out := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("读取活动行 id[%s]: %w", table, err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

// loadFoldersForSync 读取所有带 source_ref 的文件夹（含软删），按 ref 建索引。
func loadFoldersForSync(ctx context.Context, tx *sql.Tx) (map[string]existingFolder, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, source_ref, parent_id, name, sort_order, deleted_at
		 FROM folders WHERE source_ref IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("读取同步文件夹: %w", err)
	}
	defer rows.Close()
	out := make(map[string]existingFolder)
	for rows.Next() {
		var (
			e                 existingFolder
			ref               string
			deleted, parentID sql.NullInt64
		)
		if err := rows.Scan(&e.id, &ref, &parentID, &e.name, &e.order, &deleted); err != nil {
			return nil, fmt.Errorf("读取同步文件夹行: %w", err)
		}
		e.parent = parentID
		e.deleted = deleted.Valid
		out[ref] = e
	}
	return out, rows.Err()
}

func loadLinksForSync(ctx context.Context, tx *sql.Tx) (map[string]existingLink, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, source_ref, folder_id, title, url, sort_order, deleted_at
		 FROM links WHERE source_ref IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("读取同步书签: %w", err)
	}
	defer rows.Close()
	out := make(map[string]existingLink)
	for rows.Next() {
		var (
			e                 existingLink
			ref               string
			deleted, folderID sql.NullInt64
		)
		if err := rows.Scan(&e.id, &ref, &folderID, &e.title, &e.url, &e.order, &deleted); err != nil {
			return nil, fmt.Errorf("读取同步书签行: %w", err)
		}
		e.folder = folderID
		e.deleted = deleted.Valid
		out[ref] = e
	}
	return out, rows.Err()
}

// upsertSyncFolder 返回 (状态, 行 id)。存在时字段有变化才写；软删的行会被复活。
func upsertSyncFolder(ctx context.Context, tx *sql.Tx, n flatNode, parentID int64,
	rows map[string]existingFolder, now int64) (syncStatus, int64, error) {

	if e, ok := rows[n.ref]; ok {
		wantParent := sql.NullInt64{Int64: parentID, Valid: parentID != 0}
		if e.name == n.title && e.order == n.order && e.parent == wantParent && !e.deleted {
			return syncUnchanged, e.id, nil
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE folders SET parent_id = ?, name = ?, sort_order = ?, deleted_at = NULL, updated_at = ? WHERE id = ?`,
			nullableInt(parentID), n.title, n.order, now, e.id); err != nil {
			return syncUnchanged, 0, fmt.Errorf("更新同步文件夹 %q: %w", n.ref, err)
		}
		e.name, e.order, e.parent, e.deleted = n.title, n.order, wantParent, false
		rows[n.ref] = e
		return syncUpdated, e.id, nil
	}

	uid, err := newUID()
	if err != nil {
		return syncUnchanged, 0, err
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO folders(uid, source_ref, parent_id, name, sort_order, created_at, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?)`,
		uid, n.ref, nullableInt(parentID), n.title, n.order, now, now)
	if err != nil {
		return syncUnchanged, 0, fmt.Errorf("写入同步文件夹 %q: %w", n.ref, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return syncUnchanged, 0, fmt.Errorf("读取新文件夹 id: %w", err)
	}
	rows[n.ref] = existingFolder{id: id, name: n.title, order: n.order,
		parent: sql.NullInt64{Int64: parentID, Valid: parentID != 0}}
	return syncInserted, id, nil
}

func upsertSyncLink(ctx context.Context, tx *sql.Tx, n flatNode, parentID int64,
	rows map[string]existingLink, now int64) (syncStatus, int64, error) {

	if e, ok := rows[n.ref]; ok {
		wantFolder := sql.NullInt64{Int64: parentID, Valid: parentID != 0}
		if e.title == n.title && e.url == n.url && e.order == n.order && e.folder == wantFolder && !e.deleted {
			return syncUnchanged, e.id, nil
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE links SET folder_id = ?, title = ?, url = ?, sort_order = ?, deleted_at = NULL, updated_at = ? WHERE id = ?`,
			nullableInt(parentID), n.title, n.url, n.order, now, e.id); err != nil {
			return syncUnchanged, 0, fmt.Errorf("更新同步书签 %q: %w", n.ref, err)
		}
		e.title, e.url, e.order, e.folder, e.deleted = n.title, n.url, n.order, wantFolder, false
		rows[n.ref] = e
		return syncUpdated, e.id, nil
	}

	uid, err := newUID()
	if err != nil {
		return syncUnchanged, 0, err
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO links(uid, source_ref, folder_id, title, url, sort_order, created_at, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		uid, n.ref, nullableInt(parentID), n.title, n.url, n.order, now, now)
	if err != nil {
		return syncUnchanged, 0, fmt.Errorf("写入同步书签 %q: %w", n.ref, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return syncUnchanged, 0, fmt.Errorf("读取新书签 id: %w", err)
	}
	rows[n.ref] = existingLink{id: id, title: n.title, url: n.url, order: n.order,
		folder: sql.NullInt64{Int64: parentID, Valid: parentID != 0}}
	return syncInserted, id, nil
}

// ---------- 同步令牌 ----------

// ErrSyncTokenNotFound 表示要删除的令牌不存在（可能已被删掉）。
var ErrSyncTokenNotFound = errors.New("store: 同步令牌不存在")

// ErrSyncTokenNameExists 表示已有同名令牌。
var ErrSyncTokenNameExists = errors.New("store: 令牌名称已存在")

// SyncTokenView 是设置页展示的一把令牌。只含哈希（用作删除标识），绝不含明文。
type SyncTokenView struct {
	Hash       string
	Name       string
	CreatedAt  int64
	LastUsedAt int64 // 毫秒；0 表示还没用过
}

// CreateSyncToken 生成并保存一把命名令牌，不影响已有令牌；明文只返回这一次。
func (s *Store) CreateSyncToken(ctx context.Context, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("令牌名称不能为空")
	}
	var exists int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sync_tokens WHERE name = ?`, name).Scan(&exists); err != nil {
		return "", fmt.Errorf("检查令牌名称: %w", err)
	}
	if exists > 0 {
		return "", ErrSyncTokenNameExists
	}

	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("生成令牌: %w", err)
	}
	plain := base64.RawURLEncoding.EncodeToString(buf)
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sync_tokens(token_hash, name, created_at) VALUES(?, ?, ?)`,
		hashToken(plain), name, time.Now().UnixMilli())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return "", ErrSyncTokenNameExists
		}
		return "", fmt.Errorf("保存令牌: %w", err)
	}
	return plain, nil
}

// ListSyncTokens 列出全部有效令牌，新的在前。
func (s *Store) ListSyncTokens(ctx context.Context) ([]SyncTokenView, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT token_hash, name, created_at, last_used_at FROM sync_tokens ORDER BY created_at DESC, name`)
	if err != nil {
		return nil, fmt.Errorf("读取同步令牌: %w", err)
	}
	defer rows.Close()
	var out []SyncTokenView
	for rows.Next() {
		var v SyncTokenView
		var lastUsed sql.NullInt64
		if err := rows.Scan(&v.Hash, &v.Name, &v.CreatedAt, &lastUsed); err != nil {
			return nil, fmt.Errorf("读取同步令牌行: %w", err)
		}
		v.LastUsedAt = lastUsed.Int64
		out = append(out, v)
	}
	return out, rows.Err()
}

// VerifySyncToken 校验令牌明文是否正确。任意一把有效令牌都能通过；全部撤销后一律拒绝。
func (s *Store) VerifySyncToken(ctx context.Context, plain string) (bool, error) {
	if plain == "" {
		return false, nil
	}
	h := hashToken(plain)
	var stored string
	err := s.db.QueryRowContext(ctx, `SELECT token_hash FROM sync_tokens WHERE token_hash = ?`, h).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("读取令牌: %w", err)
	}
	if !subtleEqual(stored, h) {
		return false, nil
	}
	// 最近使用时间只是给设置页辨认终端用的，一分钟内最多写一次，失败也不影响同步。
	now := time.Now().UnixMilli()
	_, _ = s.db.ExecContext(ctx,
		`UPDATE sync_tokens SET last_used_at = ? WHERE token_hash = ? AND (last_used_at IS NULL OR last_used_at < ?)`,
		now, h, now-60_000)
	return true, nil
}

// HasSyncToken 报告是否至少有一把令牌。
func (s *Store) HasSyncToken(ctx context.Context) (bool, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_tokens`).Scan(&n); err != nil {
		return false, fmt.Errorf("统计令牌: %w", err)
	}
	return n > 0, nil
}

// DeleteSyncToken 按 sha256 哈希撤销单独一把令牌；不存在返回 ErrSyncTokenNotFound。
func (s *Store) DeleteSyncToken(ctx context.Context, hash string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sync_tokens WHERE token_hash = ?`, hash)
	if err != nil {
		return fmt.Errorf("撤销令牌: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("检查撤销结果: %w", err)
	}
	if n == 0 {
		return ErrSyncTokenNotFound
	}
	return nil
}

// DeleteAllSyncTokens 清空全部令牌（恢复出厂设置时调用）。
func (s *Store) DeleteAllSyncTokens(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sync_tokens`); err != nil {
		return fmt.Errorf("清空令牌: %w", err)
	}
	return nil
}

// subtleEqual 定长比较哈希，避免时序侧信道。哈希都是 64 位十六进制字符串。
func subtleEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var diff byte
	for i := range a {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}
