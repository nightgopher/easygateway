package modelcatalog

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"fmt"
	"sync"
	"time"
)

// BuiltinFetchedAt 是内嵌快照的抓取时间（RFC3339，UTC）。重新生成 data/api.json.gz 时
// 必须同步更新，否则 Admin API 展示的目录新鲜度是错的。时间一律写 UTC：抓取在
// 本机完成，直接抄本地时间会差出一个时区。
const BuiltinFetchedAt = "2026-12-05T16:04:47Z"

// builtinGZ 是构建期内嵌的 models.dev api.json 快照（gzip 压缩，约 685 KiB），
// 保证首次运行、离线或受限网络下也有目录可用。
//
//go:embed data/api.json.gz
var builtinGZ []byte

var (
	builtinOnce sync.Once
	builtin     *Catalog
	builtinErr  error
)

// LoadBuiltin 解压并解析内嵌快照。结果在进程内缓存，可重复调用；内嵌数据在构建期
// 就已固定，所以解析失败同样是确定性的，一并缓存。
func LoadBuiltin() (*Catalog, error) {
	builtinOnce.Do(func() {
		builtin, builtinErr = loadBuiltin()
	})
	return builtin, builtinErr
}

func loadBuiltin() (*Catalog, error) {
	fetchedAt, err := time.Parse(time.RFC3339, BuiltinFetchedAt)
	if err != nil {
		return nil, fmt.Errorf("modelcatalog: invalid BuiltinFetchedAt %q: %w", BuiltinFetchedAt, err)
	}
	data, err := builtinJSON()
	if err != nil {
		return nil, err
	}
	c, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("modelcatalog: embedded snapshot: %w", err)
	}
	c.source, c.fetchedAt = sourceEmbedded, fetchedAt
	return c, nil
}

// builtinJSON 解压内嵌快照。解压结果经 readAllLimited 限制在 maxDocumentSize 以内，
// 内嵌文件即使被换成 gzip 炸弹也不会无界占用内存。
func builtinJSON() ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(builtinGZ))
	if err != nil {
		return nil, fmt.Errorf("modelcatalog: embedded snapshot: %w", err)
	}
	defer zr.Close()
	data, err := readAllLimited(zr, maxDocumentSize)
	if err != nil {
		return nil, fmt.Errorf("modelcatalog: embedded snapshot: %w", err)
	}
	return data, nil
}
