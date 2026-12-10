package store

import (
	"context"
	"testing"
)

// 恢复出厂设置与 favicon 缓存的行为测试。

func TestResetAllKeepsAccount(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	if _, err := s.CreateFolder(ctx, "", "工作"); err != nil {
		t.Fatalf("建文件夹: %v", err)
	}
	if _, err := s.CreateLink(ctx, "", "GitHub", "https://github.com"); err != nil {
		t.Fatalf("建书签: %v", err)
	}
	if err := s.SetMeta(ctx, "appearance_mode", "dark"); err != nil {
		t.Fatalf("写 meta: %v", err)
	}
	if err := s.SetPassword(ctx, "hash-placeholder"); err != nil {
		t.Fatalf("写密码: %v", err)
	}
	if err := s.ResetAll(ctx); err != nil {
		t.Fatalf("重置: %v", err)
	}

	st, err := s.CountAll(ctx)
	if err != nil {
		t.Fatalf("统计: %v", err)
	}
	if st.Folders != 0 || st.Links != 0 {
		t.Fatalf("重置后仍有数据: %+v", st)
	}

	if _, err := s.GetMeta(ctx, "appearance_mode"); err == nil {
		t.Fatal("重置后 meta 还在")
	}
	if _, err := s.GetMeta(ctx, "schema_version"); err != nil {
		t.Fatal("重置不应动 schema_version")
	}
	if _, err := s.PasswordHash(ctx); err != nil {
		t.Fatalf("重置把账户清掉了: %v", err)
	}
}

func TestResetAllIsIdempotent(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	// 空库重置不能报错
	if err := s.ResetAll(ctx); err != nil {
		t.Fatalf("空库重置: %v", err)
	}
	if err := s.ResetAll(ctx); err != nil {
		t.Fatalf("重复重置: %v", err)
	}
}

func TestResetAllAllowsFreshImport(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	if _, err := s.CreateLink(ctx, "", "A", "https://a.example"); err != nil {
		t.Fatalf("建书签: %v", err)
	}
	if err := s.ResetAll(ctx); err != nil {
		t.Fatalf("重置: %v", err)
	}

	// 重置后 sort_order 应从头开始，新节点能正常排到第一位
	if _, err := s.CreateLink(ctx, "", "B", "https://b.example"); err != nil {
		t.Fatalf("重置后建书签: %v", err)
	}
	children, err := s.Children(ctx, "")
	if err != nil {
		t.Fatalf("读子项: %v", err)
	}
	if len(children) != 1 || children[0].Name != "B" {
		t.Fatalf("重置后内容不对: %+v", children)
	}
}

