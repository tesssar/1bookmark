package bookmarks

import (
	"bytes"
	"encoding/base64"
	"errors"
	"image"
	"image/png"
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

// safariHTML 模拟 macOS Safari 导出：最外层没有 <DL>，
// 「个人收藏」「书签菜单」「阅读列表」三个外壳各自独占一个 <DL>，
// 后面还跟着若干散装书签。按「第一个 <DL>」解析会丢掉外壳之后的所有内容。
const safariHTML = `<!DOCTYPE NETSCAPE-Bookmark-file-1>
<HTML>
<META HTTP-EQUIV="Content-Type" CONTENT="text/html; charset=UTF-8">
<TITLE>书签</TITLE>
<H1>书签</H1>
<DT><H3 id="BookmarksBar">个人收藏</H3>
<DL><p>
	<DT><H3>飞牛</H3>
	<DL><p>
		<DT><A HREF="https://fn.example">fnOS</A>
	</DL><p>
	<DT><A HREF="https://one.example">link1</A>
</DL><p>
<DT><H3 id="BookmarksMenu">书签菜单</H3>
<DL><p>
	<DT><A HREF="https://two.example">link2</A>
</DL><p>
<DT><H3 id="com.apple.ReadingList">阅读列表</H3>
<DL><p>
</DL><p>
<DT><A HREF="https://loose.example">散装书签</A>
</HTML>`

func TestParseSafariWithoutOuterDL(t *testing.T) {
	root, err := Parse(strings.NewReader(safariHTML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := `[F] 个人收藏
  [F] 飞牛
    [L] fnOS <https://fn.example>
  [L] link1 <https://one.example>
[F] 书签菜单
  [L] link2 <https://two.example>
[F] 阅读列表
[L] 散装书签 <https://loose.example>
`
	if got := dump(root.Children); got != want {
		t.Fatalf("Safari 结构解析不对\n--- 实际 ---\n%s--- 期望 ---\n%s", got, want)
	}
}

func TestSkipTopLevelSafari(t *testing.T) {
	root, err := Parse(strings.NewReader(safariHTML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if n := SkipTopLevel(root, []string{"收藏夹栏", "个人收藏"}); n != 1 {
		t.Fatalf("应拆掉 1 个外壳文件夹，实际 %d", n)
	}
	want := `[F] 飞牛
  [L] fnOS <https://fn.example>
[L] link1 <https://one.example>
[F] 书签菜单
  [L] link2 <https://two.example>
[F] 阅读列表
[L] 散装书签 <https://loose.example>
`
	if got := dump(root.Children); got != want {
		t.Fatalf("拆外壳后结构不对\n--- 实际 ---\n%s--- 期望 ---\n%s", got, want)
	}
}

// edgeHTML 模拟 Edge 导出：最外层套一个「收藏夹栏」，后面跟着「其他收藏夹」和根层书签。
const edgeHTML = `<!DOCTYPE NETSCAPE-Bookmark-file-1>
<DL><p>
    <DT><H3>收藏夹栏</H3>
    <DL><p>
        <DT><A HREF="https://one.example">link1</A>
        <DT><H3>工具</H3>
        <DL><p>
            <DT><A HREF="https://two.example">link2</A>
        </DL><p>
    </DL><p>
    <DT><H3>其他收藏夹</H3>
    <DL><p>
        <DT><A HREF="https://three.example">link3</A>
    </DL><p>
    <DT><A HREF="https://four.example">link4</A>
</DL><p>`

func TestSkipTopLevel(t *testing.T) {
	root, err := Parse(strings.NewReader(edgeHTML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	n := SkipTopLevel(root, []string{"收藏夹栏"})
	if n != 1 {
		t.Fatalf("应拆掉 1 个外壳文件夹，实际 %d", n)
	}
	// 「收藏夹栏」的内容原位提升到根层，「其他收藏夹」和根层书签顺序不变
	want := `[L] link1 <https://one.example>
[F] 工具
  [L] link2 <https://two.example>
[F] 其他收藏夹
  [L] link3 <https://three.example>
[L] link4 <https://four.example>
`
	if got := dump(root.Children); got != want {
		t.Fatalf("结构不对\n期望:\n%s\n实际:\n%s", want, got)
	}
}

func TestSkipTopLevelNoMatch(t *testing.T) {
	root, err := Parse(strings.NewReader(edgeHTML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	before := dump(root.Children)
	if n := SkipTopLevel(root, []string{"书签栏", "  "}); n != 0 {
		t.Fatalf("不该拆掉任何文件夹，实际 %d", n)
	}
	if got := dump(root.Children); got != before {
		t.Fatalf("不该改动结构")
	}
	if n := SkipTopLevel(nil, []string{"收藏夹栏"}); n != 0 {
		t.Fatalf("nil 树应返回 0")
	}
}

func TestSkipTopLevelOnlyTopLevel(t *testing.T) {
	// 同名文件夹出现在子层时不应被拆
	root, err := Parse(strings.NewReader(edgeHTML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	// 先把「工具」改名成「收藏夹栏」，再剥顶层
	for _, n := range root.Children {
		if n.IsFolder && n.Name == "收藏夹栏" {
			for _, c := range n.Children {
				if c.IsFolder {
					c.Name = "收藏夹栏"
				}
			}
		}
	}
	SkipTopLevel(root, []string{"收藏夹栏"})
	found := false
	for _, n := range root.Children {
		if n.IsFolder && n.Name == "收藏夹栏" {
			found = true
		}
	}
	if !found {
		t.Fatal("子层里的同名文件夹不该被拆掉")
	}
}

// 造一个最小的合法 PNG（1×1），用于 ICON 解析测试。
// PNG 结构：signature + IHDR + IDAT + IEND，这里用 Go 标准库 image/png 生成。
func tinyPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestParseKeepsICON(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString(tinyPNG(t))
	src := `<DL><p>
    <DT><A HREF="https://with-icon.example" ICON="data:image/png;base64,` + b64 + `">有图标</A>
    <DT><A HREF="https://plain.example">没图标</A>
</DL><p>`

	root, err := Parse(strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	byURL := map[string]*store.TreeNode{}
	for _, n := range root.Children {
		byURL[n.URL] = n
	}
	// ICON 属性被忽略，书签本身应能正常解析
	with := byURL["https://with-icon.example"]
	if with == nil || with.Name != "有图标" || with.URL != "https://with-icon.example" {
		t.Fatalf("带 ICON 的书签应正常解析: %+v", with)
	}
	plain := byURL["https://plain.example"]
	if plain == nil || plain.Name != "没图标" || plain.URL != "https://plain.example" {
		t.Fatalf("没 ICON 的书签应正常解析: %+v", plain)
	}
}

