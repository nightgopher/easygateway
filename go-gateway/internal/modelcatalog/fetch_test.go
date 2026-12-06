package modelcatalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// roundTripFunc 让测试能直接提供 *http.Client，验证 Fetch 用的是调用方传入的 client。
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestFetchReturnsRawBody(t *testing.T) {
	const body = `{"alpha":{"api":"https://api.example.com/v1","models":{"m":{"limit":{"context":8}}}}}`
	var gotMethod, gotPath, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotAccept = r.Method, r.URL.RequestURI(), r.Header.Get("Accept")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()

	data, err := Fetch(context.Background(), nil, srv.URL+"/api.json") // client 为 nil：走默认 client
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if string(data) != body {
		t.Errorf("Fetch body = %q, want the unmodified response body %q", data, body)
	}
	if gotMethod != http.MethodGet || gotPath != "/api.json" || gotAccept != "application/json" {
		t.Errorf("request = %s %s Accept=%q", gotMethod, gotPath, gotAccept)
	}
	if _, err := Parse(data); err != nil {
		t.Errorf("Parse(fetched body): %v", err)
	}
}

func TestFetchUsesProvidedClient(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(`{"custom":true}`)),
		}, nil
	})}
	data, err := Fetch(context.Background(), client, "https://catalog.invalid/api.json")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if calls != 1 || string(data) != `{"custom":true}` {
		t.Errorf("custom client calls = %d, body = %q", calls, data)
	}
}

func TestFetchNon200IsError(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusNotFound, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
		}))
		data, err := Fetch(context.Background(), nil, srv.URL)
		srv.Close()
		if err == nil {
			t.Errorf("HTTP %d: Fetch succeeded with %q", status, data)
			continue
		}
		if data != nil {
			t.Errorf("HTTP %d: Fetch returned data together with an error", status)
		}
		if !strings.Contains(err.Error(), "HTTP "+strconv.Itoa(status)) {
			t.Errorf("HTTP %d: error = %q, want it to mention the status code", status, err)
		}
	}
}

func TestFetchErrorTruncatesBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "<html>\n\t"+strings.Repeat("x", 5000)+"</html>")
	}))
	defer srv.Close()

	_, err := Fetch(context.Background(), nil, srv.URL)
	if err == nil {
		t.Fatal("Fetch succeeded, want error")
	}
	msg := err.Error()
	t.Logf("error: %q", msg)
	if !strings.Contains(msg, "HTTP 502") || !strings.Contains(msg, "<html>") {
		t.Errorf("error should carry the status and a short head of the body: %q", msg)
	}
	if n := strings.Count(msg, "x"); n > maxErrorSnippet {
		t.Errorf("error carries %d body bytes, limit is %d", n, maxErrorSnippet)
	}
	if strings.Contains(msg, "</html>") {
		t.Errorf("error carries the tail of a %d byte body", 5000)
	}
	if strings.ContainsAny(msg, "\n\t\r") {
		t.Errorf("raw control characters from the body leaked into the error: %q", msg)
	}
}

func TestFetchErrorsRedactURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "boom")
	}))
	secretURL := strings.Replace(srv.URL, "http://", "http://user:SECRET@", 1) + "/api.json?token=SECRET2"
	// 带凭据的地址必须仍是 httptest 的回环地址：测试绝不能把请求（哪怕只是假凭据）发出本机。
	if host := hostOf(t, secretURL); host != "127.0.0.1" && host != "::1" && host != "localhost" {
		t.Fatalf("refusing to fetch non-loopback URL host %q", host)
	}

	_, err := Fetch(context.Background(), nil, secretURL)
	if err == nil {
		t.Fatal("Fetch succeeded, want HTTP 500 error")
	}
	msg := err.Error()
	if strings.Contains(msg, "SECRET") {
		t.Errorf("error leaks URL credentials: %q", msg)
	}
	if !strings.Contains(msg, "/api.json") || !strings.Contains(msg, "HTTP 500") || !strings.Contains(msg, "boom") {
		t.Errorf("error should keep the redacted path, status and body head: %q", msg)
	}

	srv.Close()
	if _, err := Fetch(context.Background(), nil, secretURL); err == nil {
		t.Fatal("Fetch against a closed server succeeded")
	} else if strings.Contains(err.Error(), "SECRET") {
		t.Errorf("transport error leaks URL credentials: %q", err.Error())
	}

	if _, err := Fetch(context.Background(), nil, "://user:SECRET@host/api.json"); err == nil {
		t.Fatal("Fetch with an invalid URL succeeded")
	} else if strings.Contains(err.Error(), "SECRET") {
		t.Errorf("invalid-URL error leaks URL credentials: %q", err.Error())
	}
}

func TestFetchHonorsContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Fetch(ctx, nil, srv.URL)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

// 钉住约定好的上限：默认 client 超时 15s、响应体不超过 64 MiB、错误里的正文不超过 200 字节。
func TestFetchLimitsMatchContract(t *testing.T) {
	if defaultFetchClient.Timeout != 15*time.Second {
		t.Errorf("default client timeout = %s, want 15s", defaultFetchClient.Timeout)
	}
	if maxDocumentSize != 64<<20 || maxErrorSnippet != 200 {
		t.Errorf("limits = %d bytes / %d bytes, want 64 MiB / 200 bytes", maxDocumentSize, maxErrorSnippet)
	}
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func TestReadAllLimited(t *testing.T) {
	cases := []struct {
		name    string
		size    int
		limit   int64
		wantErr error
	}{
		{"empty", 0, 10, nil},
		{"below limit", 9, 10, nil},
		{"exactly at limit", 10, 10, nil},
		{"one byte over", 11, 10, errBodyTooLarge},
		{"far over", 5000, 10, errBodyTooLarge},
	}
	for _, tc := range cases {
		src := strings.Repeat("a", tc.size)
		got, err := readAllLimited(strings.NewReader(src), tc.limit)
		if !errors.Is(err, tc.wantErr) {
			t.Errorf("%s: error = %v, want %v", tc.name, err, tc.wantErr)
		}
		if err == nil && string(got) != src {
			t.Errorf("%s: data length = %d, want %d", tc.name, len(got), tc.size)
		}
	}
	boom := errors.New("boom")
	if _, err := readAllLimited(failingReader{boom}, 10); !errors.Is(err, boom) {
		t.Errorf("read error = %v, want %v", err, boom)
	}
}

func TestSaveAndLoadFileRoundTrip(t *testing.T) {
	raw, err := builtinJSON()
	if err != nil {
		t.Fatalf("builtinJSON: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "api.json")                                     // 父目录不存在：由 SaveFile 创建
	fetchedAt := time.Date(2026, 12, 5, 15, 40, 0, 500e6, time.FixedZone("CST", 8*3600)) // 07:40:00.5Z

	if err := SaveFile(path, raw, fetchedAt); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}

	// 落盘格式是"信封 + 原样载荷"：data 与传入的字节完全一致，没有逐字段重编码。
	onDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if prefix := `{"fetched_at":"2026-12-05T07:40:00Z","data":`; !bytes.HasPrefix(onDisk, []byte(prefix)) || onDisk[len(onDisk)-1] != '}' {
		t.Errorf("cache does not start with the expected envelope, got %.80q", onDisk)
	}
	if !bytes.Equal(onDisk[len(`{"fetched_at":"2026-12-05T07:40:00Z","data":`):len(onDisk)-1], raw) {
		t.Error("cached payload differs from the bytes passed to SaveFile")
	}
	if runtime.GOOS != "windows" {
		if mode := fileMode(t, path); mode != 0600 {
			t.Errorf("new cache mode = %o, want 600", mode)
		}
	}

	c, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	info := c.Info()
	if info.Source != "file" {
		t.Errorf("Source = %q, want file", info.Source)
	}
	if want := time.Date(2026, 12, 5, 7, 40, 0, 0, time.UTC); !info.FetchedAt.Equal(want) || info.FetchedAt.Location() != time.UTC {
		t.Errorf("FetchedAt = %s (%s), want %s (UTC): RFC3339 only keeps whole seconds", info.FetchedAt, info.FetchedAt.Location(), want)
	}
	want, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if info.Providers <= 0 || info.Models <= 0 {
		t.Fatalf("LoadFile returned an empty catalog: %+v", info)
	}
	if info.Providers != want.Info().Providers || info.Models != want.Info().Models {
		t.Errorf("counts = %+v, want %+v", info, want.Info())
	}
	for _, key := range [][2]string{{"zhipuai-coding-plan", "glm-5.3"}, {"openai", "gpt-6.1-sol"}} {
		got, ok := c.Lookup(key[0], key[1])
		expected, _ := want.Lookup(key[0], key[1])
		if !ok || !reflect.DeepEqual(got, expected) {
			t.Errorf("Lookup(%q, %q) differs after the round trip: %+v vs %+v", key[0], key[1], got, expected)
		}
	}
}

func TestSaveFilePreservesModeAndReplacesContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.json")
	if err := os.WriteFile(path, []byte("stale content that must be fully replaced"), 0640); err != nil {
		t.Fatal(err)
	}
	for _, doc := range []string{`{"first":{}}`, `{"second":{"models":{"m":{}}}}`} {
		if err := SaveFile(path, []byte(doc), time.Unix(0, 0).UTC()); err != nil {
			t.Fatalf("SaveFile(%s): %v", doc, err)
		}
		onDisk, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var cf cacheFile
		if err := json.Unmarshal(onDisk, &cf); err != nil {
			t.Fatalf("cache is not valid JSON: %v", err)
		}
		if string(cf.Data) != doc || cf.FetchedAt != "1970-01-01T00:00:00Z" {
			t.Errorf("cache = %s, want envelope around %s", onDisk, doc)
		}
		if runtime.GOOS != "windows" {
			if mode := fileMode(t, path); mode != 0640 {
				t.Errorf("cache mode = %o, want the pre-existing 640", mode)
			}
		}
	}
}

func TestSaveFileRejectsInvalidDataAndKeepsCache(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "api.json")
	now := time.Date(2026, 12, 5, 7, 40, 0, 0, time.UTC)
	if err := SaveFile(path, []byte(`{"alpha":{}}`), now); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", `[]`, `null`, `"text"`, `{"alpha":{}} trailing`, `{"alpha":{`, `{"alpha":{}}{"beta":{}}`} {
		if err := SaveFile(path, []byte(bad), now); err == nil {
			t.Errorf("SaveFile(%q) succeeded, want error", bad)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(after, before) {
			t.Errorf("SaveFile(%q) modified the existing cache", bad)
		}
		assertDirEntries(t, dir, "api.json")
	}
	// 带首尾空白的合法对象可以保存，载荷原样保留。
	if err := SaveFile(path, []byte(" {\"alpha\":{}} \n"), now); err != nil {
		t.Errorf("SaveFile with surrounding whitespace: %v", err)
	}
}

func TestSaveFileRefusesDirectoryTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "api.json")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := SaveFile(target, []byte(`{}`), time.Now()); err == nil {
		t.Fatal("SaveFile over a directory succeeded")
	}
	assertDirEntries(t, dir, "api.json")
}

func TestLoadFileErrors(t *testing.T) {
	cases := []struct{ name, content string }{
		{"empty file", ""},
		{"binary garbage", "\x00\x01\x02not json"},
		{"truncated json", `{"fetched_at":"2026-12-05T07:40:00Z","data":{"alpha":{}`},
		{"top-level array", `[]`},
		{"fetched_at missing", `{"data":{"alpha":{}}}`},
		{"fetched_at invalid", `{"fetched_at":"yesterday","data":{"alpha":{}}}`},
		{"data missing", `{"fetched_at":"2026-12-05T07:40:00Z"}`},
		{"data is null", `{"fetched_at":"2026-12-05T07:40:00Z","data":null}`},
		{"data is an array", `{"fetched_at":"2026-12-05T07:40:00Z","data":[]}`},
		{"envelope truncated", `{"fetched_at":"2026-12-05T07:40:00Z","data":{"alpha":{"models":{`},
		{"envelope has trailing garbage", `{"fetched_at":"2026-12-05T07:40:00Z","data":{} } }`},
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "api.json")
	for _, tc := range cases {
		if err := os.WriteFile(path, []byte(tc.content), 0600); err != nil {
			t.Fatal(err)
		}
		c, err := LoadFile(path)
		if err == nil {
			t.Errorf("%s: LoadFile succeeded with %+v, want error", tc.name, c.Info())
		}
		if c != nil {
			t.Errorf("%s: LoadFile returned a catalog together with an error", tc.name)
		}
	}

	if c, err := LoadFile(filepath.Join(dir, "missing.json")); err == nil || c != nil {
		t.Errorf("LoadFile(missing) = %+v, %v; want error", c, err)
	}
	if c, err := LoadFile(dir); err == nil || c != nil {
		t.Errorf("LoadFile(directory) = %+v, %v; want error", c, err)
	}
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func hostOf(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return u.Hostname()
}

func assertDirEntries(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("dir %s contains %v, want %v (no leftover temp files)", dir, got, want)
	}
}
