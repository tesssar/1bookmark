package store

import (
	"context"
	"errors"
	"testing"
)

// seed 用 sampleTree 填库，返回根层 uid 与「书签栏」uid。
func seed(t *testing.T, s *Store) (string, string) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.ReplaceAll(ctx, sampleTree()); err != nil {
		t.Fatalf("ReplaceAll: %v", err)
	}
	root, err := s.Children(ctx, "")
	if err != nil {
		t.Fatalf("Children: %v", err)
	}
	if len(root) != 2 {
		t.Fatalf("根层应有 2 项，实际 %d", len(root))
	}
	bar := root[0]
	if bar.Kind != KindFolder {
		t.Fatalf("根层第一项应是文件夹")
	}
	return root[1].UID, bar.UID
}

func TestRenameAndUpdateLink(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	linkUID, barUID := seed(t, s)

	if err := s.Rename(ctx, barUID, "常用"); err != nil {
		t.Fatalf("Rename 文件夹: %v", err)
	}
	crumbs, err := s.Breadcrumb(ctx, barUID)
	if err != nil {
		t.Fatalf("Breadcrumb: %v", err)
	}
	if crumbs[0].Name != "常用" {
		t.Fatalf("文件夹名未生效: %q", crumbs[0].Name)
	}

	if err := s.UpdateLink(ctx, linkUID, "新标题", "https://new.example"); err != nil {
		t.Fatalf("UpdateLink: %v", err)
	}
	hits, err := s.Search(ctx, "new.example", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 1 || hits[0].Title != "新标题" {
		t.Fatalf("书签修改未生效: %+v", hits)
	}

	if err := s.Rename(ctx, "不存在的uid", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("改不存在的节点应返回 ErrNotFound，实际 %v", err)
	}
}

func TestCreateAppendsToEnd(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, barUID := seed(t, s)

	folderUID, err := s.CreateFolder(ctx, barUID, "新文件夹")
	if err != nil {
		t.Fatalf("CreateFolder: %v", err)
	}
	linkUID, err := s.CreateLink(ctx, barUID, "新书签", "https://new.example")
	if err != nil {
		t.Fatalf("CreateLink: %v", err)
	}
	if folderUID == "" || linkUID == "" || folderUID == linkUID {
		t.Fatalf("uid 生成异常: %q %q", folderUID, linkUID)
	}

	children, err := s.Children(ctx, barUID)
	if err != nil {
		t.Fatalf("Children: %v", err)
	}
	got := names(children)
	want := []string{"link1", "工具", "link3", "新文件夹", "新书签"}
	if len(got) != len(want) {
		t.Fatalf("子项数量不对: %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("顺序不对: 期望 %v，实际 %v", want, got)
		}
	}

	if _, err := s.CreateFolder(ctx, "不存在的uid", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("在不存在的文件夹下新建应返回 ErrNotFound，实际 %v", err)
	}
}

func TestDeleteMixedBatch(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	linkUID, barUID := seed(t, s)

	children, _ := s.Children(ctx, barUID)
	var toolUID string
	for _, c := range children {
		if c.Name == "工具" {
			toolUID = c.UID
		}
	}
	if toolUID == "" {
		t.Fatal("没找到「工具」文件夹")
	}

	// 一次删掉一个文件夹（含子树）和一条根层书签
	n, err := s.Delete(ctx, []string{toolUID, linkUID, "已经是空的uid"})
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if n != 3 { // 工具 + link2 + link4
		t.Fatalf("删除记录数应为 3，实际 %d", n)
	}

	st, err := s.CountAll(ctx)
	if err != nil {
		t.Fatalf("CountAll: %v", err)
	}
	if st.Folders != 1 || st.Links != 2 {
		t.Fatalf("删除后应剩 1 文件夹 2 书签，实际 %+v", st)
	}

	// 已删除的再删一次不报错，也不重复计数
	if n, err := s.Delete(ctx, []string{toolUID}); err != nil || n != 0 {
		t.Fatalf("重复删除应返回 0，实际 n=%d err=%v", n, err)
	}
}

func TestReorder(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, barUID := seed(t, s)

	children, _ := s.Children(ctx, barUID)
	order := []string{children[2].UID, children[0].UID, children[1].UID}
	if err := s.Reorder(ctx, barUID, order); err != nil {
		t.Fatalf("Reorder: %v", err)
	}
	after, _ := s.Children(ctx, barUID)
	got := names(after)
	want := []string{"link3", "link1", "工具"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("重排后顺序不对: 期望 %v，实际 %v", want, got)
		}
	}

	// 少一项、多一项、含未知 uid 都应被拒绝
	if err := s.Reorder(ctx, barUID, order[:2]); !errors.Is(err, ErrOrderMismatch) {
		t.Fatalf("少一项应返回 ErrOrderMismatch，实际 %v", err)
	}
	if err := s.Reorder(ctx, barUID, append(append([]string{}, order...), "未知")); !errors.Is(err, ErrOrderMismatch) {
		t.Fatalf("多一项应返回 ErrOrderMismatch，实际 %v", err)
	}
	if err := s.Reorder(ctx, barUID, []string{order[0], order[0], order[1]}); !errors.Is(err, ErrOrderMismatch) {
		t.Fatalf("重复 uid 应返回 ErrOrderMismatch，实际 %v", err)
	}
}

func TestMove(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	linkUID, barUID := seed(t, s)

	children, _ := s.Children(ctx, barUID)
	var toolUID string
	for _, c := range children {
		if c.Name == "工具" {
			toolUID = c.UID
		}
	}

	// 把根层书签移进「工具」
	if err := s.Move(ctx, []string{linkUID}, toolUID); err != nil {
		t.Fatalf("Move: %v", err)
	}
	inTool, _ := s.Children(ctx, toolUID)
	if len(inTool) != 2 || inTool[1].UID != linkUID {
		t.Fatalf("移动后「工具」里应有 2 项且新项在末尾: %+v", inTool)
	}
	root, _ := s.Children(ctx, "")
	if len(root) != 1 {
		t.Fatalf("根层应只剩 1 项，实际 %d", len(root))
	}

	// 移回根层
	if err := s.Move(ctx, []string{linkUID}, ""); err != nil {
		t.Fatalf("Move 回根层: %v", err)
	}
	root, _ = s.Children(ctx, "")
	if len(root) != 2 || root[1].UID != linkUID {
		t.Fatalf("移回根层后应在末尾: %+v", root)
	}

	// 不能把文件夹移进自己的子层
	if err := s.Move(ctx, []string{barUID}, toolUID); !errors.Is(err, ErrInvalidMove) {
		t.Fatalf("移进自己的子层应返回 ErrInvalidMove，实际 %v", err)
	}
	// 也不能移给自己
	if err := s.Move(ctx, []string{barUID}, barUID); !errors.Is(err, ErrInvalidMove) {
		t.Fatalf("移给自己应返回 ErrInvalidMove，实际 %v", err)
	}

	// 目标不存在
	if err := s.Move(ctx, []string{linkUID}, "不存在的uid"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("目标不存在应返回 ErrNotFound，实际 %v", err)
	}
}

func TestFolderOptionsExcludesSubtree(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, barUID := seed(t, s)

	children, _ := s.Children(ctx, barUID)
	var toolUID string
	for _, c := range children {
		if c.Name == "工具" {
			toolUID = c.UID
		}
	}

	all, err := s.FolderOptions(ctx, nil)
	if err != nil {
		t.Fatalf("FolderOptions: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("应有 2 个可选文件夹，实际 %d: %+v", len(all), all)
	}

	// 排除「书签栏」后，它自己与子层都不该出现
	rest, err := s.FolderOptions(ctx, []string{barUID})
	if err != nil {
		t.Fatalf("FolderOptions: %v", err)
	}
	if len(rest) != 0 {
		t.Fatalf("排除后应为空，实际 %+v", rest)
	}

	// 排除子层只影响它自己
	rest, err = s.FolderOptions(ctx, []string{toolUID})
	if err != nil {
		t.Fatalf("FolderOptions: %v", err)
	}
	if len(rest) != 1 || rest[0].UID != barUID {
		t.Fatalf("排除「工具」后应只剩「书签栏」: %+v", rest)
	}
}
