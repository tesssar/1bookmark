package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
)

func syncStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// syncChildUIDs 取某层子项的 uid 列表（未删除），用于验证 uid 稳定性。
func syncChildUIDs(t *testing.T, s *Store, parentUID string) []string {
	t.Helper()
	cs, err := s.Children(context.Background(), parentUID)
	if err != nil {
		t.Fatalf("Children(%q): %v", parentUID, err)
	}
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.UID)
	}
	return out
}

func syncChildNames(t *testing.T, s *Store, parentUID string) []string {
	t.Helper()
	cs, err := s.Children(context.Background(), parentUID)
	if err != nil {
		t.Fatalf("Children(%q): %v", parentUID, err)
	}
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Name)
	}
	return out
}

// 树：
//
//	(根) 工具(文件夹 f1): [GitHub l1, 语法 l2], 独立书签 l3
func sampleSyncTree() []*SyncNode {
	return []*SyncNode{
		{Ref: "f1", Title: "工具", Folder: true, Children: []*SyncNode{
			{Ref: "l1", Title: "GitHub", URL: "https://github.com"},
			{Ref: "l2", Title: "语法", URL: "https://example.org/grammar"},
		}},
		{Ref: "l3", Title: "独立", URL: "https://example.net"},
	}
}

func TestSyncTreeInsertThenIdempotent(t *testing.T) {
	ctx := context.Background()
	s := syncStore(t)

	st, err := s.SyncTree(ctx, sampleSyncTree(), nil)
	if err != nil {
		t.Fatalf("SyncTree 首次: %v", err)
	}
	if st.Created != 4 || st.Updated != 0 || st.Deleted != 0 || !st.Changed {
		t.Fatalf("首次统计 = %+v, 期望 Created=4 其它 0", st)
	}
	uids := syncChildUIDs(t, s, "")

	// 再同步一次完全相同的树：什么都不该变，uid 保持稳定。
	st, err = s.SyncTree(ctx, sampleSyncTree(), nil)
	if err != nil {
		t.Fatalf("SyncTree 二次: %v", err)
	}
	if st.Created != 0 || st.Updated != 0 || st.Deleted != 0 || st.Changed {
		t.Fatalf("二次统计 = %+v, 期望全部 0 且 Changed=false", st)
	}
	if got := syncChildUIDs(t, s, ""); !reflect.DeepEqual(got, uids) {
		t.Fatalf("uid 漂移: %v -> %v", uids, got)
	}
}

func TestSyncTreeUpdateAndMove(t *testing.T) {
	ctx := context.Background()
	s := syncStore(t)
	if _, err := s.SyncTree(ctx, sampleSyncTree(), nil); err != nil {
		t.Fatalf("首次同步: %v", err)
	}
	folderUID := syncChildUIDs(t, s, "")[0] // f1

	// 改标题、改网址，并把 l3 移进 f1。
	tree := []*SyncNode{
		{Ref: "f1", Title: "开发工具", Folder: true, Children: []*SyncNode{
			{Ref: "l1", Title: "GitHub", URL: "https://github.com/new"},
			{Ref: "l2", Title: "语法", URL: "https://example.org/grammar"},
			{Ref: "l3", Title: "独立", URL: "https://example.net"},
		}},
	}
	st, err := s.SyncTree(ctx, tree, nil)
	if err != nil {
		t.Fatalf("更新同步: %v", err)
	}
	// f1 改名、l1 改网址、l3 从根层移进 f1 = 3 处更新；l2 未变。
	if st.Updated != 3 || st.Created != 0 || st.Deleted != 0 {
		t.Fatalf("更新统计 = %+v, 期望 Updated=3", st)
	}
	if got := syncChildUIDs(t, s, "")[0]; got != folderUID {
		t.Fatalf("文件夹 uid 变了: %s -> %s", folderUID, got)
	}
	if got := syncChildNames(t, s, folderUID); !reflect.DeepEqual(got, []string{"GitHub", "语法", "独立"}) {
		t.Fatalf("f1 子项 = %v", got)
	}
}

func TestSyncTreeDeletesAndResurrects(t *testing.T) {
	ctx := context.Background()
	s := syncStore(t)
	if _, err := s.SyncTree(ctx, sampleSyncTree(), nil); err != nil {
		t.Fatalf("首次同步: %v", err)
	}

	// 浏览器删掉 l2 和 l3，只留 f1 + l1。
	tree := []*SyncNode{
		{Ref: "f1", Title: "工具", Folder: true, Children: []*SyncNode{
			{Ref: "l1", Title: "GitHub", URL: "https://github.com"},
		}},
	}
	st, err := s.SyncTree(ctx, tree, nil)
	if err != nil {
		t.Fatalf("删除同步: %v", err)
	}
	if st.Deleted != 2 {
		t.Fatalf("删除统计 = %+v, 期望 Deleted=2", st)
	}
	if got := syncChildNames(t, s, ""); !reflect.DeepEqual(got, []string{"工具"}) {
		t.Fatalf("根层 = %v", got)
	}

	// 浏览器又把它们加回来：应按 ref 复活，uid 不变。
	st, err = s.SyncTree(ctx, sampleSyncTree(), nil)
	if err != nil {
		t.Fatalf("复活同步: %v", err)
	}
	if st.Created != 0 || st.Updated != 2 {
		t.Fatalf("复活统计 = %+v, 期望 Created=0 Updated=2（复活两条）", st)
	}
	if got := syncChildNames(t, s, ""); !reflect.DeepEqual(got, []string{"工具", "独立"}) {
		t.Fatalf("复活后根层 = %v", got)
	}
}

func TestSyncTreeShellStrip(t *testing.T) {
	ctx := context.Background()
	s := syncStore(t)
	// 顶层外壳「收藏夹栏」应被拆掉，其子项提升到根层。
	tree := []*SyncNode{
		{Ref: "bar", Title: "收藏夹栏", Folder: true, Children: []*SyncNode{
			{Ref: "l1", Title: "A", URL: "https://a.example"},
			{Ref: "sub", Title: "子文件夹", Folder: true, Children: []*SyncNode{
				{Ref: "l2", Title: "B", URL: "https://b.example"},
			}},
		}},
	}
	st, err := s.SyncTree(ctx, tree, []string{"收藏夹栏", "个人收藏", "书签栏"})
	if err != nil {
		t.Fatalf("外壳同步: %v", err)
	}
	if st.Created != 3 { // 不建 bar 文件夹，只建 l1 + sub 文件夹 + l2
		t.Fatalf("外壳统计 = %+v, 期望 Created=3", st)
	}
	if got := syncChildNames(t, s, ""); !reflect.DeepEqual(got, []string{"A", "子文件夹"}) {
		t.Fatalf("根层 = %v（外壳应被拆掉）", got)
	}
	subUID := syncChildUIDs(t, s, "")[1]
	if got := syncChildNames(t, s, subUID); !reflect.DeepEqual(got, []string{"B"}) {
		t.Fatalf("子文件夹内容 = %v", got)
	}
}

func TestSyncTreeRejectsEmpty(t *testing.T) {
	ctx := context.Background()
	s := syncStore(t)
	if _, err := s.SyncTree(ctx, nil, nil); err != ErrEmptySyncTree {
		t.Fatalf("空树错误 = %v, 期望 ErrEmptySyncTree", err)
	}
}

func TestSyncTokenLifecycle(t *testing.T) {
	ctx := context.Background()
	s := syncStore(t)

	has, err := s.HasSyncToken(ctx)
	if err != nil || has {
		t.Fatalf("初始 HasSyncToken = %v, %v", has, err)
	}
	ok, err := s.VerifySyncToken(ctx, "anything")
	if err != nil || ok {
		t.Fatalf("无令牌时校验 = %v, %v", ok, err)
	}

	plain1, err := s.CreateSyncToken(ctx, "Edge-Mac")
	if err != nil || plain1 == "" {
		t.Fatalf("CreateSyncToken: %q, %v", plain1, err)
	}
	has, _ = s.HasSyncToken(ctx)
	if !has {
		t.Fatal("生成后 HasSyncToken 应为 true")
	}
	ok, err = s.VerifySyncToken(ctx, plain1)
	if err != nil || !ok {
		t.Fatalf("正确令牌校验 = %v, %v", ok, err)
	}
	ok, err = s.VerifySyncToken(ctx, "wrong-token")
	if err != nil || ok {
		t.Fatalf("错误令牌校验 = %v, %v", ok, err)
	}

	// 第二把令牌：第一把依然有效，重名被拒绝。
	plain2, err := s.CreateSyncToken(ctx, "Firefox-Mac")
	if err != nil {
		t.Fatalf("生成第二把令牌: %v", err)
	}
	if _, err := s.CreateSyncToken(ctx, "Edge-Mac"); err != ErrSyncTokenNameExists {
		t.Fatalf("重名错误 = %v, 期望 ErrSyncTokenNameExists", err)
	}
	ok, _ = s.VerifySyncToken(ctx, plain1)
	if !ok {
		t.Fatal("生成新令牌不应让旧令牌失效")
	}
	ok, _ = s.VerifySyncToken(ctx, plain2)
	if !ok {
		t.Fatal("第二把令牌应有效")
	}
	list, err := s.ListSyncTokens(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListSyncTokens = %+v, %v, 期望 2 把", list, err)
	}
	if list[0].Name != "Firefox-Mac" || list[0].Hash != hashToken(plain2) ||
		list[0].LastUsedAt == 0 || list[1].Name != "Edge-Mac" {
		t.Fatalf("令牌列表明细不对: %+v", list)
	}

	// 只删第一把：第二把不受影响。
	if err := s.DeleteSyncToken(ctx, hashToken(plain1)); err != nil {
		t.Fatalf("删除单把令牌: %v", err)
	}
	if err := s.DeleteSyncToken(ctx, hashToken(plain1)); err != ErrSyncTokenNotFound {
		t.Fatalf("重复删除错误 = %v, 期望 ErrSyncTokenNotFound", err)
	}
	ok, _ = s.VerifySyncToken(ctx, plain1)
	if ok {
		t.Fatal("已删除令牌应失效")
	}
	ok, _ = s.VerifySyncToken(ctx, plain2)
	if !ok {
		t.Fatal("其余令牌应继续有效")
	}

	if err := s.DeleteAllSyncTokens(ctx); err != nil {
		t.Fatalf("清空令牌: %v", err)
	}
	has, _ = s.HasSyncToken(ctx)
	if has {
		t.Fatal("清空后 HasSyncToken 应为 false")
	}
}
