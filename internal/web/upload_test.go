package web

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

// 正好等于上限应当接受，超过一个字节必须报错，
// 不能把截断后的内容当成完整文件。
func TestReadLimited(t *testing.T) {
	const limit = 1024

	ok, err := readLimited(bytes.NewReader(bytes.Repeat([]byte("a"), limit)), limit)
	if err != nil {
		t.Fatalf("等于上限时返回错误: %v", err)
	}
	if len(ok) != limit {
		t.Fatalf("读取长度 = %d, 想要 %d", len(ok), limit)
	}

	_, err = readLimited(strings.NewReader(strings.Repeat("a", limit+1)), limit)
	if !errors.Is(err, errUploadTooLarge) {
		t.Fatalf("超过上限时 err = %v, 想要 errUploadTooLarge", err)
	}

	small, err := readLimited(strings.NewReader("hello"), limit)
	if err != nil {
		t.Fatalf("正常内容返回错误: %v", err)
	}
	if string(small) != "hello" {
		t.Fatalf("内容 = %q", small)
	}
}
