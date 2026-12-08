package bookmarks

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/tesssar/1bookmark/internal/store"
)

// sampleHTML 模拟浏览器导出的文件：<DT>、<p> 都不闭合，文件夹与书签交错。
const sampleHTML = `<!DOCTYPE NETSCAPE-Bookmark-file-1>
<META HTTP-EQUIV="Content-Type" CONTENT="text/html; charset=UTF-8">
<TITLE>Bookmarks</TITLE>
<H1>Bookmarks</H1>
<DL><p>
    <DT><H3 ADD_DATE="1700000000" PERSONAL_TOOLBAR_FOLDER="true">书签栏</H3>
    <DL><p>
        <DT><A HREF="https://one.example" ADD_DATE="1">link1</A>
        <DT><H3>工具</H3>
        <DL><p>
            <DT><A HREF="https://two.example">link2</A>
        </DL><p>
        <DT><A HREF="https://three.example">link3</A>
    </DL><p>
    <DT><A HREF="https://four.example">link4</A>
</DL><p>`

// dump 把树压成一行文本，便于比较结构与顺序。
func dump(nodes []*store.TreeNode) string {
	var sb strings.Builder
	var walk func(list []*store.TreeNode, depth int)
	walk = func(list []*store.TreeNode, depth int) {
		for _, n := range list {
			sb.WriteString(strings.Repeat("  ", depth))
			if n.IsFolder {
				sb.WriteString("[F] " + n.Name + "\n")
				walk(n.Children, depth+1)
			} else {
				sb.WriteString("[L] " + n.Name + " <" + n.URL + ">\n")
			}
		}
	}
	walk(nodes, 0)
	return sb.String()
}

const wantDump = `[F] 书签栏
  [L] link1 <https://one.example>
  [F] 工具
    [L] link2 <https://two.example>
  [L] link3 <https://three.example>
[L] link4 <https://four.example>
`

func TestParseKeepsHierarchyAndOrder(t *testing.T) {
	root, err := Parse(strings.NewReader(sampleHTML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := dump(root.Children); got != wantDump {
		t.Fatalf("解析结果不对\n--- 实际 ---\n%s--- 期望 ---\n%s", got, wantDump)
	}
}

func TestParseEdgeCases(t *testing.T) {
	const src = `<DL><p>
    <DT><H3>空文件夹</H3>
    <DT><A HREF="https://no-title.example"></A>
    <DT><A>没有 href 的条目</A>
    <DT><H3></H3>
    <DL><p>
        <DT><A HREF="https://inner.example">内层</A>
    </DL><p>
</DL><p>`

	root, err := Parse(strings.NewReader(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := `[F] 空文件夹
[L] https://no-title.example <https://no-title.example>
[F] 未命名文件夹
  [L] 内层 <https://inner.example>
`
	if got := dump(root.Children); got != want {
		t.Fatalf("边界情况解析不对\n--- 实际 ---\n%s--- 期望 ---\n%s", got, want)
	}
}

func TestParseRejectsNonBookmarkHTML(t *testing.T) {
	_, err := Parse(strings.NewReader("<html><body><p>这不是书签文件</p></body></html>"))
	if !errors.Is(err, ErrNotBookmarks) {
		t.Fatalf("应返回 ErrNotBookmarks, got %v", err)
	}
}

func TestWriteThenParseRoundTrip(t *testing.T) {
	root, err := Parse(strings.NewReader(sampleHTML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	var buf bytes.Buffer
	if err := Write(&buf, root); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if !strings.HasPrefix(buf.String(), "<!DOCTYPE NETSCAPE-Bookmark-file-1>") {
		t.Fatalf("输出应以 Netscape DOCTYPE 开头:\n%s", buf.String())
	}

	again, err := Parse(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("回环 Parse: %v", err)
	}
	if got := dump(again.Children); got != wantDump {
		t.Fatalf("回环后结构变了\n--- 实际 ---\n%s--- 期望 ---\n%s", got, wantDump)
	}
}

func TestWriteEscapesSpecialChars(t *testing.T) {
	root := &store.TreeNode{IsFolder: true, Children: []*store.TreeNode{
		{Name: `引号"与<标签>`, URL: `https://x.example/?a=1&b="2"`},
	}}

	var buf bytes.Buffer
	if err := Write(&buf, root); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if strings.Contains(buf.String(), `<标签>`) {
		t.Fatalf("输出未转义 HTML 特殊字符:\n%s", buf.String())
	}

	again, err := Parse(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(again.Children) != 1 {
		t.Fatalf("回环后子项数 = %d", len(again.Children))
	}
	got := again.Children[0]
	if got.Name != `引号"与<标签>` {
		t.Fatalf("标题回环后变了: %q", got.Name)
	}
	if got.URL != `https://x.example/?a=1&b="2"` {
		t.Fatalf("网址回环后变了: %q", got.URL)
	}
}

func TestWriteNilRoot(t *testing.T) {
	var buf bytes.Buffer
	if err := Write(&buf, nil); err != nil {
		t.Fatalf("Write(nil): %v", err)
	}
	if !strings.Contains(buf.String(), "<DL><p>") {
		t.Fatalf("空树也应输出合法的空 DL:\n%s", buf.String())
	}
}
