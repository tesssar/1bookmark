package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// sampleTree 刻意让文件夹和书签交错排列，用来验证原始顺序不丢。
//
//	根层: 书签栏(文件夹), link4
//	书签栏: link1, 工具(文件夹), link3
//	工具:   link2
func sampleTree() *TreeNode {
	return &TreeNode{IsFolder: true, Children: []*TreeNode{
		{IsFolder: true, Name: "书签栏", Children: []*TreeNode{
			{Name: "link1", URL: "https://one.example"},
			{IsFolder: true, Name: "工具", Children: []*TreeNode{
				{Name: "link2", URL: "https://two.example"},
			}},
			{Name: "link3", URL: "https://three.example"},
		}},
		{Name: "link4", URL: "https://four.example"},
	}}
}

func names(cs []Child) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Name)
	}
	return out
}

func findChild(t *testing.T, cs []Child, name string) Child {
	t.Helper()
	for _, c := range cs {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("未找到子项 %q，实际有 %v", name, names(cs))
	return Child{}
}

func TestReplaceAllPreservesInterleavedOrder(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	st, err := s.ReplaceAll(ctx, sampleTree())
	if err != nil {
		t.Fatalf("ReplaceAll: %v", err)
	}
	if st.Folders != 2 || st.Links != 4 {
		t.Fatalf("统计不对: %+v", st)
	}

	root, err := s.Children(ctx, "")
	if err != nil {
		t.Fatalf("Children(根层): %v", err)
	}
	if got, want := names(root), []string{"书签栏", "link4"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("根层顺序 = %v, 期望 %v", got, want)
	}

	bar := findChild(t, root, "书签栏")
	if bar.Kind != KindFolder {
		t.Fatalf("书签栏应为文件夹")
	}
	if bar.Count != 3 {
		t.Fatalf("书签栏角标 = %d, 期望 3（含子层 link2）", bar.Count)
	}

	inBar, err := s.Children(ctx, bar.UID)
	if err != nil {
		t.Fatalf("Children(书签栏): %v", err)
	}
	if got, want := names(inBar), []string{"link1", "工具", "link3"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("书签栏内顺序 = %v, 期望 %v（文件夹与书签必须交错保序）", got, want)
	}

	tools := findChild(t, inBar, "工具")
	if tools.Count != 1 {
		t.Fatalf("工具角标 = %d, 期望 1", tools.Count)
	}
}

func TestBreadcrumb(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	if _, err := s.ReplaceAll(ctx, sampleTree()); err != nil {
		t.Fatalf("ReplaceAll: %v", err)
	}

	root, _ := s.Children(ctx, "")
	bar := findChild(t, root, "书签栏")
	inBar, _ := s.Children(ctx, bar.UID)
	tools := findChild(t, inBar, "工具")

	crumbs, err := s.Breadcrumb(ctx, tools.UID)
	if err != nil {
		t.Fatalf("Breadcrumb: %v", err)
	}
	var got []string
	for _, c := range crumbs {
		got = append(got, c.Name)
	}
	if want := []string{"书签栏", "工具"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("面包屑 = %v, 期望 %v", got, want)
	}

	if empty, err := s.Breadcrumb(ctx, ""); err != nil || len(empty) != 0 {
		t.Fatalf("根层面包屑应为空切片, got %v err %v", empty, err)
	}
}

func TestSearch(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	if _, err := s.ReplaceAll(ctx, sampleTree()); err != nil {
		t.Fatalf("ReplaceAll: %v", err)
	}

	hits, err := s.Search(ctx, "two", 0)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 1 || hits[0].Title != "link2" {
		t.Fatalf("按网址搜 two = %+v", hits)
	}
	if hits[0].Path != "书签栏 / 工具" {
		t.Fatalf("结果路径 = %q, 期望 %q", hits[0].Path, "书签栏 / 工具")
	}

	// 大小写不敏感
	hits, err = s.Search(ctx, "LINK1", 0)
	if err != nil || len(hits) != 1 {
		t.Fatalf("按标题搜 LINK1 = %+v err %v", hits, err)
	}

	// 根层书签的路径为空串
	hits, err = s.Search(ctx, "four", 0)
	if err != nil || len(hits) != 1 || hits[0].Path != "" {
		t.Fatalf("根层书签路径应为空: %+v err %v", hits, err)
	}

	// 通配符必须被当成普通字符
	hits, err = s.Search(ctx, "%", 0)
	if err != nil {
		t.Fatalf("Search(%%): %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("%% 不应匹配任何书签, got %+v", hits)
	}

	if none, err := s.Search(ctx, "   ", 0); err != nil || len(none) != 0 {
		t.Fatalf("空白查询应返回空, got %+v err %v", none, err)
	}
}

func TestExportTreeRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	if _, err := s.ReplaceAll(ctx, sampleTree()); err != nil {
		t.Fatalf("ReplaceAll: %v", err)
	}

	tree, err := s.ExportTree(ctx)
	if err != nil {
		t.Fatalf("ExportTree: %v", err)
	}
	if len(tree.Children) != 2 {
		t.Fatalf("根层子项数 = %d, 期望 2", len(tree.Children))
	}
	bar := tree.Children[0]
	if !bar.IsFolder || bar.Name != "书签栏" || len(bar.Children) != 3 {
		t.Fatalf("书签栏结构不对: %+v", bar)
	}
	if bar.Children[0].Name != "link1" || bar.Children[1].Name != "工具" || bar.Children[2].Name != "link3" {
		t.Fatalf("书签栏内顺序不对: %v", []string{bar.Children[0].Name, bar.Children[1].Name, bar.Children[2].Name})
	}
	if len(bar.Children[1].Children) != 1 || bar.Children[1].Children[0].URL != "https://two.example" {
		t.Fatalf("工具子层不对: %+v", bar.Children[1])
	}
}

func TestSoftDeleteSubtree(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	if _, err := s.ReplaceAll(ctx, sampleTree()); err != nil {
		t.Fatalf("ReplaceAll: %v", err)
	}

	root, _ := s.Children(ctx, "")
	bar := findChild(t, root, "书签栏")
	if err := s.SoftDeleteFolder(ctx, bar.UID); err != nil {
		t.Fatalf("SoftDeleteFolder: %v", err)
	}

	after, err := s.Children(ctx, "")
	if err != nil {
		t.Fatalf("Children: %v", err)
	}
	if got, want := names(after), []string{"link4"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("软删除后根层 = %v, 期望 %v", got, want)
	}

	st, err := s.CountAll(ctx)
	if err != nil {
		t.Fatalf("CountAll: %v", err)
	}
	if st.Folders != 0 || st.Links != 1 {
		t.Fatalf("软删除后统计 = %+v, 期望 {0 1}", st)
	}

	hits, _ := s.Search(ctx, "link2", 0)
	if len(hits) != 0 {
		t.Fatalf("子树里的书签应一并软删除, 仍能搜到 %+v", hits)
	}

	// 删除是幂等的：已经删掉的再删一次不报错，也不重复计数。
	// 管理界面批量删除时，别的标签页刚删掉的项不应该让整批失败。
	if n, err := s.Delete(ctx, []string{bar.UID}); err != nil || n != 0 {
		t.Fatalf("重复删除应返回 0 条且不报错，实际 n=%d err=%v", n, err)
	}
}

func TestReplaceAllTwiceKeepsCounts(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	if _, err := s.ReplaceAll(ctx, sampleTree()); err != nil {
		t.Fatalf("首次 ReplaceAll: %v", err)
	}
	st, err := s.ReplaceAll(ctx, sampleTree())
	if err != nil {
		t.Fatalf("二次 ReplaceAll: %v", err)
	}
	if st.Folders != 2 || st.Links != 4 {
		t.Fatalf("二次导入统计 = %+v, 期望 {2 4}", st)
	}

	all, err := s.CountAll(ctx)
	if err != nil {
		t.Fatalf("CountAll: %v", err)
	}
	if all != st {
		t.Fatalf("库内未删除数据 = %+v, 期望 %+v（旧数据应已软删除）", all, st)
	}

	root, _ := s.Children(ctx, "")
	if got, want := names(root), []string{"书签栏", "link4"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("二次导入后根层 = %v, 期望 %v", got, want)
	}
}

func TestMeta(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	if v, err := s.GetMeta(ctx, "schema_version"); err != nil || v != "1" {
		t.Fatalf("schema_version = %q err %v", v, err)
	}
	if _, err := s.GetMeta(ctx, "不存在的键"); err == nil {
		t.Fatalf("不存在的键应返回 ErrNotFound")
	}
	if err := s.SetMeta(ctx, "last_import", "x"); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}
	if err := s.SetMeta(ctx, "last_import", "y"); err != nil {
		t.Fatalf("SetMeta 覆盖: %v", err)
	}
	if v, _ := s.GetMeta(ctx, "last_import"); v != "y" {
		t.Fatalf("last_import = %q, 期望 y", v)
	}
}

func TestChildrenNotFound(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	if _, err := s.Children(ctx, "no-such-uid"); err == nil {
		t.Fatalf("不存在的文件夹应返回 ErrNotFound")
	}
}
