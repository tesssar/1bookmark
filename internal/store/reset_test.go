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
	if err := s.SaveFavicon(ctx, Favicon{Host: "github.com", File: "github.com.png", Bytes: 100, Status: "ok"}); err != nil {
		t.Fatalf("写 favicon: %v", err)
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
	if _, ok, err := s.FaviconStatus(ctx, "github.com"); err != nil || ok {
		t.Fatalf("重置后 favicon 记录还在 (ok=%v err=%v)", ok, err)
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

func TestFaviconRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	if _, ok, err := s.FaviconStatus(ctx, "example.com"); err != nil || ok {
		t.Fatalf("不存在的记录应返回 ok=false (ok=%v err=%v)", ok, err)
	}

	rec := Favicon{Host: "example.com", File: "example.com.png", Bytes: 512, Status: "ok"}
	if err := s.SaveFavicon(ctx, rec); err != nil {
		t.Fatalf("写入: %v", err)
	}
	got, ok, err := s.FaviconStatus(ctx, "example.com")
	if err != nil || !ok {
		t.Fatalf("读回失败 (ok=%v err=%v)", ok, err)
	}
	if got.File != rec.File || got.Bytes != rec.Bytes || got.Status != "ok" {
		t.Fatalf("读回内容不对: %+v", got)
	}
	if got.FetchedAt == 0 {
		t.Fatal("FetchedAt 应有值")
	}

	// 覆盖写：同一个 host 换文件
	rec.File = "example.com.ico"
	rec.Bytes = 64
	if err := s.SaveFavicon(ctx, rec); err != nil {
		t.Fatalf("覆盖写: %v", err)
	}
	got, _, _ = s.FaviconStatus(ctx, "example.com")
	if got.File != "example.com.ico" || got.Bytes != 64 {
		t.Fatalf("覆盖写没生效: %+v", got)
	}
}

func TestEvictFaviconsKeepsMisses(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	// 两个成功记录各 100 字节，一个 miss 记录不占空间
	must := func(f Favicon) {
		if err := s.SaveFavicon(ctx, f); err != nil {
			t.Fatalf("写入 %s: %v", f.Host, err)
		}
	}
	must(Favicon{Host: "a.com", File: "a.com.png", Bytes: 100, Status: "ok"})
	must(Favicon{Host: "b.com", File: "b.com.png", Bytes: 100, Status: "ok"})
	must(Favicon{Host: "c.com", Status: "miss"})

	total, err := s.TotalFaviconBytes(ctx)
	if err != nil {
		t.Fatalf("统计: %v", err)
	}
	if total != 200 {
		t.Fatalf("总占用应为 200，实际 %d", total)
	}

	// 上限给 150：必须淘汰掉一个 ok 记录，miss 必须留着
	victims, err := s.EvictFavicons(ctx, 150)
	if err != nil {
		t.Fatalf("淘汰: %v", err)
	}
	if len(victims) != 1 {
		t.Fatalf("应淘汰 1 条，实际 %d 条: %+v", len(victims), victims)
	}

	if _, ok, _ := s.FaviconStatus(ctx, "c.com"); !ok {
		t.Fatal("miss 记录不应被淘汰")
	}
	remaining, err := s.TotalFaviconBytes(ctx)
	if err != nil {
		t.Fatalf("统计: %v", err)
	}
	if remaining != 100 {
		t.Fatalf("淘汰后应剩 100，实际 %d", remaining)
	}
}

func TestEvictFaviconsNoopUnderLimit(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	if err := s.SaveFavicon(ctx, Favicon{Host: "a.com", File: "a.com.png", Bytes: 10, Status: "ok"}); err != nil {
		t.Fatalf("写入: %v", err)
	}
	victims, err := s.EvictFavicons(ctx, 1<<20)
	if err != nil {
		t.Fatalf("淘汰: %v", err)
	}
	if len(victims) != 0 {
		t.Fatalf("未超限不应淘汰，实际 %d 条", len(victims))
	}
}
