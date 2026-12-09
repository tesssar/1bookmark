package store

import (
	"context"
	"testing"
)

// TestSnapshotRestoreUndoesEdits 验证「取消」的真撤销语义：
// 进入编辑模式时拍快照，之后做的所有改动（新建 / 改名 / 移动 / 删除 / 排序）
// 都能被一次恢复全部撤销回快照那一刻的状态。
func TestSnapshotRestoreUndoesEdits(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	linkUID, barUID := seed(t, s)

	// 进入编辑模式：拍快照
	snap, err := s.ExportSnapshot(ctx)
	if err != nil {
		t.Fatalf("ExportSnapshot: %v", err)
	}
	payload, err := MarshalSnapshot(snap)
	if err != nil {
		t.Fatalf("MarshalSnapshot: %v", err)
	}

	// 编辑模式里做一堆改动
	if err := s.Rename(ctx, barUID, "改过的名字"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if err := s.UpdateLink(ctx, linkUID, "改过的标题", "https://changed.example"); err != nil {
		t.Fatalf("UpdateLink: %v", err)
	}
	if _, err := s.CreateLink(ctx, barUID, "新建的", "https://new.example"); err != nil {
		t.Fatalf("CreateLink: %v", err)
	}
	if _, err := s.CreateFolder(ctx, "", "新建文件夹"); err != nil {
		t.Fatalf("CreateFolder: %v", err)
	}
	if _, err := s.Delete(ctx, []string{linkUID}); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	// 撤销：按快照恢复
	tree, err := UnmarshalSnapshot(payload)
	if err != nil {
		t.Fatalf("UnmarshalSnapshot: %v", err)
	}
	if err := s.RestoreSnapshot(ctx, tree); err != nil {
		t.Fatalf("RestoreSnapshot: %v", err)
	}

	// 恢复后的树应该和快照一模一样
	after, err := s.ExportSnapshot(ctx)
	if err != nil {
		t.Fatalf("ExportSnapshot: %v", err)
	}
	if got, want := snapshotShape(after), snapshotShape(snap); got != want {
		t.Fatalf("恢复后的树与快照不一致\n得到: %s\n期望: %s", got, want)
	}

	// 快照里的 uid 必须原样保留 —— 撤销不能把对外标识换掉
	restored, err := s.Children(ctx, "")
	if err != nil {
		t.Fatalf("Children: %v", err)
	}
	if len(restored) != 2 {
		t.Fatalf("根层应有 2 项，实际 %d：%v", len(restored), names(restored))
	}
	if restored[0].UID != barUID {
		t.Fatalf("文件夹 uid 变了：%q -> %q", barUID, restored[0].UID)
	}
	if restored[1].UID != linkUID {
		t.Fatalf("书签 uid 变了：%q -> %q", linkUID, restored[1].UID)
	}
	if restored[0].Name != "书签栏" {
		t.Fatalf("文件夹名未恢复：%q", restored[0].Name)
	}
	if restored[1].Name != "link4" || restored[1].URL != "https://four.example" {
		t.Fatalf("书签未恢复：%+v", restored[1])
	}
}

// snapshotShape 把一棵树压成一行可比较的字符串。
func snapshotShape(n *SnapshotNode) string {
	if n == nil {
		return ""
	}
	out := ""
	for _, c := range n.Children {
		out += c.UID + ":" + c.Name
		if c.URL != "" {
			out += "=" + c.URL
		}
		if len(c.Children) > 0 {
			out += "(" + snapshotShape(c) + ")"
		}
		out += ";"
	}
	return out
}

// TestEditSnapshotLifecycle 验证编辑快照的存取：存了能读，读了能删，
// 没存过的时候读要返回「不存在」而不是报错。
func TestEditSnapshotLifecycle(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if _, _, ok, err := s.LoadEditSnapshot(ctx, "token-1"); err != nil {
		t.Fatalf("LoadEditSnapshot: %v", err)
	} else if ok {
		t.Fatalf("没有快照时不应返回存在")
	}

	if err := s.SaveEditSnapshot(ctx, "token-1", `{"uid":"x"}`); err != nil {
		t.Fatalf("SaveEditSnapshot: %v", err)
	}
	payload, created, ok, err := s.LoadEditSnapshot(ctx, "token-1")
	if err != nil {
		t.Fatalf("LoadEditSnapshot: %v", err)
	}
	if !ok {
		t.Fatalf("快照应存在")
	}
	if payload != `{"uid":"x"}` {
		t.Fatalf("快照内容不对: %q", payload)
	}
	if created <= 0 {
		t.Fatalf("拍摄时间不对: %d", created)
	}

	// 同一会话再存一次是覆盖，不是新增
	if err := s.SaveEditSnapshot(ctx, "token-1", `{"uid":"y"}`); err != nil {
		t.Fatalf("SaveEditSnapshot 覆盖: %v", err)
	}
	payload, _, _, err = s.LoadEditSnapshot(ctx, "token-1")
	if err != nil {
		t.Fatalf("LoadEditSnapshot: %v", err)
	}
	if payload != `{"uid":"y"}` {
		t.Fatalf("快照未被覆盖: %q", payload)
	}

	// 换一个会话就是另一份快照
	if err := s.SaveEditSnapshot(ctx, "token-2", `{"uid":"z"}`); err != nil {
		t.Fatalf("SaveEditSnapshot: %v", err)
	}

	if err := s.DeleteEditSnapshot(ctx, "token-1"); err != nil {
		t.Fatalf("DeleteEditSnapshot: %v", err)
	}
	if _, _, ok, err := s.LoadEditSnapshot(ctx, "token-1"); err != nil {
		t.Fatalf("LoadEditSnapshot: %v", err)
	} else if ok {
		t.Fatalf("删除后快照仍存在")
	}
	if _, _, ok, err := s.LoadEditSnapshot(ctx, "token-2"); err != nil {
		t.Fatalf("LoadEditSnapshot: %v", err)
	} else if !ok {
		t.Fatalf("删除一个会话不该影响另一个")
	}
}
