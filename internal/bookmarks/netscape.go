// Package bookmarks 负责 Netscape 书签 HTML 的解析与序列化。
//
// 浏览器导出的书签文件是"能被浏览器解析但不合规"的 HTML：<DT> 和 <p> 基本都不闭合。
// 这里用 golang.org/x/net/html 按 HTML5 规则解析，让解析器自动补齐结构，
// 再按 <H3>（文件夹）与 <A>（书签）的出现顺序还原成一棵内存树。
package bookmarks

import (
	"errors"
	"fmt"
	stdhtml "html"
	"io"
	"strings"

	"golang.org/x/net/html"

	"github.com/tesssar/1bookmark/internal/store"
)

// ErrNotBookmarks 表示文件里找不到任何书签条目，不是书签导出文件。
var ErrNotBookmarks = errors.New("bookmarks: 文件里没有书签条目，不是浏览器导出的书签文件")

// Parse 解析浏览器导出的书签 HTML，返回以根层为根的树。
// 文件夹与书签严格按文件出现顺序排列，顶层外壳文件夹原样保留。
//
// 顶层条目取「文档里所有没有 <DT> 祖先的 <DT>」，而不是「第一个 <DL> 里的条目」：
// Chrome / Edge / Firefox 的文件最外层有一个 <DL> 包住全部内容，
// 而 Safari（macOS）导出的文件根本没有这一层 —— <DT><H3>个人收藏</H3> 直接跟在
// <H1> 后面，它的内容独占一个 <DL>，后面还并排着「书签菜单」「阅读列表」
// 以及若干散装书签。按「第一个 <DL>」解析会把这层外壳悄悄吃掉，
// 并且把外壳之后的所有内容整段丢掉。
func Parse(r io.Reader) (*store.TreeNode, error) {
	doc, err := html.Parse(r)
	if err != nil {
		return nil, fmt.Errorf("解析 HTML: %w", err)
	}
	dts := topLevelDTs(doc)
	if len(dts) == 0 {
		return nil, ErrNotBookmarks
	}
	var children []*store.TreeNode
	for _, dt := range dts {
		if node := parseDT(dt); node != nil {
			children = append(children, node)
		}
	}
	return &store.TreeNode{IsFolder: true, Children: children}, nil
}

// topLevelDTs 按文档顺序找出所有没有 <DT> 祖先的 <DT>。
// 出现在文件夹内部（<DT> 里再套 <DT>）的条目属于子层，不算顶层。
func topLevelDTs(root *html.Node) []*html.Node {
	var out []*html.Node
	var walk func(n *html.Node, insideDT bool)
	walk = func(n *html.Node, insideDT bool) {
		if n.Type == html.ElementNode && n.Data == "dt" {
			if !insideDT {
				out = append(out, n)
			}
			insideDT = true
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, insideDT)
		}
	}
	walk(root, false)
	return out
}

// SkipTopLevel 把顶层中名字命中 names 的文件夹原位拆掉：它的子项直接提升到根层，
// 原来的位置关系保持不变。names 里的名字做 TrimSpace 后精确匹配，不区分大小写。
// 返回被拆掉的文件夹个数。
//
// 主流浏览器导出的文件都会在最外层套一层（或几层）固定名字的文件夹：
// Edge 是「收藏夹栏 / 其他收藏夹」，Chrome 是「书签栏 / 其他书签」，
// Safari 是「个人收藏 / 书签菜单 / 阅读列表」，Firefox 是
// 「书签工具栏 / 书签菜单 / 其他书签」。这些外壳对单用户自建的书签墙没有意义，
// 导入时可以把名字写进名单里的那些拆掉。
func SkipTopLevel(root *store.TreeNode, names []string) int {
	if root == nil || len(names) == 0 {
		return 0
	}
	want := make(map[string]bool, len(names))
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n != "" {
			want[strings.ToLower(n)] = true
		}
	}
	if len(want) == 0 {
		return 0
	}

	skipped := 0
	out := make([]*store.TreeNode, 0, len(root.Children))
	for _, n := range root.Children {
		if n == nil {
			continue
		}
		if n.IsFolder && want[strings.ToLower(strings.TrimSpace(n.Name))] {
			skipped++
			out = append(out, n.Children...) // 子项原位提升，顺序不变
			continue
		}
		out = append(out, n)
	}
	root.Children = out
	return skipped
}

// WrapTopLevel 是 SkipTopLevel 的逆操作：把根层的全部内容包进一个名为 name 的顶层文件夹。
//
// 导入时剥掉的外壳，导出时原样恢复，这样导出的文件再导入回来层级完全一致，
// 不会出现「每导出一次就少一层」的漂移。
// name 为空或根层本来就是空的时什么都不做。
func WrapTopLevel(root *store.TreeNode, name string) {
	name = strings.TrimSpace(name)
	if root == nil || name == "" || len(root.Children) == 0 {
		return
	}
	root.Children = []*store.TreeNode{{
		IsFolder: true,
		Name:     name,
		Children: root.Children,
	}}
}

// parseDL 解析一个 <DL> 的直接子条目。
func parseDL(dl *html.Node) []*store.TreeNode {
	var out []*store.TreeNode
	for c := dl.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode || c.Data != "dt" {
			continue
		}
		if node := parseDT(c); node != nil {
			out = append(out, node)
		}
	}
	return out
}

// parseDT 解析一个 <DT>：含 <H3> 是文件夹，含 <A> 是书签。
func parseDT(dt *html.Node) *store.TreeNode {
	var h3, a, innerDL *html.Node
	for c := dt.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode {
			continue
		}
		switch c.Data {
		case "h3":
			if h3 == nil {
				h3 = c
			}
		case "a":
			if a == nil {
				a = c
			}
		case "dl":
			if innerDL == nil {
				innerDL = c
			}
		}
	}

	if h3 != nil {
		node := &store.TreeNode{IsFolder: true, Name: textOf(h3)}
		if node.Name == "" {
			node.Name = "未命名文件夹"
		}
		sub := innerDL
		if sub == nil {
			sub = nextSiblingDL(dt)
		}
		if sub != nil {
			node.Children = parseDL(sub)
		}
		return node
	}

	if a != nil {
		href := strings.TrimSpace(attr(a, "href"))
		if href == "" {
			return nil // 没有网址的条目没有意义
		}
		title := textOf(a)
		if title == "" {
			title = href
		}
		return &store.TreeNode{Name: title, URL: href}
	}
	return nil
}

// nextSiblingDL 找 <DT> 后面紧跟的 <DL>。遇到下一个 <DT> 就说明没有子层。
func nextSiblingDL(n *html.Node) *html.Node {
	for s := n.NextSibling; s != nil; s = s.NextSibling {
		if s.Type != html.ElementNode {
			continue
		}
		switch s.Data {
		case "dl":
			return s
		case "dt":
			return nil
		}
	}
	return nil
}

// textOf 取出节点内的全部文本。
func textOf(n *html.Node) string {
	var sb strings.Builder
	var walk func(*html.Node)
	walk = func(x *html.Node) {
		if x.Type == html.TextNode {
			sb.WriteString(x.Data)
			return
		}
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return strings.TrimSpace(sb.String())
}

// attr 取属性值，属性名不区分大小写。
func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

// Write 把书签树序列化成 Netscape 书签 HTML，浏览器可直接导入。
// 不写 ADD_DATE 等时间属性：内存树里没有这些字段，备份以恢复内容为准。
func Write(w io.Writer, root *store.TreeNode) error {
	var sb strings.Builder
	sb.WriteString("<!DOCTYPE NETSCAPE-Bookmark-file-1>\n")
	sb.WriteString(`<META HTTP-EQUIV="Content-Type" CONTENT="text/html; charset=UTF-8">` + "\n")
	sb.WriteString("<TITLE>Bookmarks</TITLE>\n")
	sb.WriteString("<H1>Bookmarks</H1>\n")

	var nodes []*store.TreeNode
	if root != nil {
		nodes = root.Children
	}
	writeDL(&sb, nodes, 0)

	if _, err := io.WriteString(w, sb.String()); err != nil {
		return fmt.Errorf("写出书签 HTML: %w", err)
	}
	return nil
}

func writeDL(sb *strings.Builder, nodes []*store.TreeNode, depth int) {
	indent := strings.Repeat("    ", depth)
	sb.WriteString(indent + "<DL><p>\n")
	for _, n := range nodes {
		if n == nil {
			continue
		}
		if n.IsFolder {
			sb.WriteString(indent + "    <DT><H3>" + stdhtml.EscapeString(n.Name) + "</H3>\n")
			writeDL(sb, n.Children, depth+1)
			continue
		}
		sb.WriteString(indent + "    <DT><A HREF=\"" + stdhtml.EscapeString(n.URL) + "\">" +
			stdhtml.EscapeString(n.Name) + "</A>\n")
	}
	sb.WriteString(indent + "</DL><p>\n")
}
