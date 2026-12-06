package modelcatalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

const (
	// fetchTimeout 是 Fetch 在 client 为 nil 时使用的默认超时。
	fetchTimeout = 15 * time.Second

	// maxErrorSnippet 限制写进错误文本的响应体长度：错误会进日志，不能整段倾倒上游正文。
	maxErrorSnippet = 200

	// maxCacheFileSize 是缓存文件的读取上限。缓存比原文多一层信封，所以比
	// maxDocumentSize 多留 1 MiB 余量。
	maxCacheFileSize = maxDocumentSize + 1<<20

	// tempPattern 是 SaveFile 临时文件的命名模式，固定短名以免撞上文件名长度限制。
	tempPattern = ".modelcatalog-*.tmp"

	// cachePerm 是新建缓存文件的权限：缓存不是机密，但也不必让其他用户读到。
	cachePerm fs.FileMode = 0600
)

var (
	defaultFetchClient = &http.Client{Timeout: fetchTimeout}

	errBodyTooLarge = errors.New("body exceeds size limit")
)

// Fetch 仅下载并返回原始 JSON 字节，不解析、不落盘。client 为 nil 时使用带 15s 超时
// 的默认 client。状态码不是 200、响应体超过 maxDocumentSize 都返回 error。
//
// 错误会进日志，所以文本里只带脱敏后的地址（去掉 userinfo 和 query）以及至多 200 字节
// 的响应体开头。
func Fetch(ctx context.Context, client *http.Client, rawURL string) ([]byte, error) {
	if client == nil {
		client = defaultFetchClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("modelcatalog: fetch %s: %w", redactURL(rawURL), unwrapURLError(err))
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("modelcatalog: fetch %s: %w", redactURL(rawURL), unwrapURLError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("modelcatalog: fetch %s: HTTP %d%s", redactURL(rawURL), resp.StatusCode, errorSnippet(resp.Body))
	}
	data, err := readAllLimited(resp.Body, maxDocumentSize)
	if err != nil {
		return nil, fmt.Errorf("modelcatalog: fetch %s: %w", redactURL(rawURL), err)
	}
	return data, nil
}

// unwrapURLError 去掉 net/http、net/url 包在最外层的 *url.Error：它的文本带着完整 URL
// （含 query），不能原样进日志；真正的原因在 Err 里，保留下来仍可用 errors.Is 判断。
func unwrapURLError(err error) error {
	var uerr *url.Error
	if errors.As(err, &uerr) && uerr.Err != nil {
		return uerr.Err
	}
	return err
}

// redactURL 只保留 scheme://host/path：userinfo 和 query 里可能带着凭据。
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(invalid URL)"
	}
	u.User, u.RawQuery, u.ForceQuery, u.Fragment = nil, "", false, ""
	return u.String()
}

// errorSnippet 读取响应体开头至多 maxErrorSnippet 字节，折叠空白并去掉不可打印字符，
// 返回形如 ": snippet" 的后缀（响应体为空时返回空串）。上游正文未经信任，不能让它
// 在日志里伪造换行或塞进整页内容。
func errorSnippet(r io.Reader) string {
	raw, _ := io.ReadAll(io.LimitReader(r, maxErrorSnippet))
	snippet := strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case !unicode.IsPrint(r):
			return -1
		}
		return r
	}, string(raw))
	if snippet = strings.TrimSpace(snippet); snippet != "" {
		return ": " + snippet
	}
	return ""
}

// readAllLimited 读取 r 的全部内容，但超过 limit 字节时返回 errBodyTooLarge，避免异常
// 响应或 gzip 炸弹无界占用内存。
func readAllLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errBodyTooLarge
	}
	return data, nil
}

// cacheFile 是磁盘缓存的外层信封。data 原样携带 api.json（RawMessage），读写都不会
// 逐字段重编码上游文档。
type cacheFile struct {
	FetchedAt string          `json:"fetched_at"`
	Data      json.RawMessage `json:"data"`
}

// LoadFile 读取 SaveFile 写出的本地缓存。读取、解析任何一步失败都返回 error：
// 失败意味着"未知"，绝不能当成一个空目录继续用。
func LoadFile(path string) (*Catalog, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("modelcatalog: read cache %s: %w", path, err)
	}
	defer f.Close()
	raw, err := readAllLimited(f, maxCacheFileSize)
	if err != nil {
		return nil, fmt.Errorf("modelcatalog: read cache %s: %w", path, err)
	}
	var cf cacheFile
	if err := json.Unmarshal(raw, &cf); err != nil {
		return nil, fmt.Errorf("modelcatalog: cache %s is malformed: %w", path, err)
	}
	fetchedAt, err := time.Parse(time.RFC3339, cf.FetchedAt)
	if err != nil {
		return nil, fmt.Errorf("modelcatalog: cache %s has invalid fetched_at %q: %w", path, cf.FetchedAt, err)
	}
	c, err := Parse(cf.Data)
	if err != nil {
		return nil, fmt.Errorf("modelcatalog: cache %s is malformed: %w", path, err)
	}
	c.source, c.fetchedAt = sourceFile, fetchedAt
	return c, nil
}

// SaveFile 原子写入缓存：先写同目录的临时文件并 fsync，再 rename 覆盖，读者不会看到
// 写了一半的文件。已有文件的权限保持不变，新文件为 0600。
//
// data 必须是一个合法的 JSON 对象，否则直接报错且不碰已有缓存——保证这里写出的文件
// 一定读得回来。fetchedAt 以 UTC 的 RFC3339 保存，精度为秒。
func SaveFile(path string, data []byte, fetchedAt time.Time) error {
	// 先完整校验再落盘。json.Valid 要求整个 data 恰好是一个 JSON 文档，包括尾部没有
	// 多余内容。
	if firstByte(data) != '{' || !json.Valid(data) {
		return fmt.Errorf("modelcatalog: save cache %s: data is not a single JSON object", path)
	}
	// 信封固定不到 50 字节，一次分配足够。
	buf := make([]byte, 0, len(data)+64)
	buf = append(buf, `{"fetched_at":"`...)
	buf = fetchedAt.UTC().AppendFormat(buf, time.RFC3339)
	buf = append(buf, `","data":`...)
	buf = append(buf, data...)
	buf = append(buf, '}')
	return writeFileAtomic(path, buf)
}

// writeFileAtomic 以"临时文件 + fsync + rename"的方式把 data 写到 path。
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("modelcatalog: save cache %s: %w", path, err)
	}
	perm := cachePerm
	if info, err := os.Stat(path); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("modelcatalog: save cache %s: not a regular file", path)
		}
		perm = info.Mode().Perm()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("modelcatalog: save cache %s: %w", path, err)
	}

	tmp, err := os.CreateTemp(dir, tempPattern)
	if err != nil {
		return fmt.Errorf("modelcatalog: save cache %s: %w", path, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // rename 成功后这里只是清理一个已不存在的路径

	if err = tmp.Chmod(perm); err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmpName, path)
	}
	if err != nil {
		return fmt.Errorf("modelcatalog: save cache %s: %w", path, err)
	}
	return nil
}
