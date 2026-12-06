// Package modelcatalog 提供模型元数据目录（输入模态、工具/推理能力、token 上限、
// 单价），数据来自 models.dev 开放目录。它只用来补齐 providers.yaml 里留空的字段：
// 目录查不到一律当作"未知"，绝不把"没有数据"当成 0（尤其不能按 0 冒充免费）。
//
// 解析对类型错误是防御性的：上游某个字段类型不对，只丢那一个字段；某一条目不是
// 对象，只丢那一条目；只有文档本身不合法才整体报错。
package modelcatalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Entry 是目录里一个模型的元数据，只保留网关用得到的字段。
type Entry struct {
	ProviderID                                           string
	ModelID                                              string
	Released                                             string // YYYY-MM-DD；上游少数只精确到月，形如 YYYY-MM，原样保留。可能为空
	Reasoning                                            bool
	ToolCall                                             bool
	InputModalities                                      []string // text / image / audio / video / pdf（保持上游顺序，去空）
	ContextTokens                                        int
	OutputTokens                                         int
	InputPerM, OutputPerM, CacheReadPerM, CacheWritePerM float64 // USD / 百万 token
	HasPrice                                             bool    // input 或 output 任一 > 0。套餐类模型四项全 0 时为 false（"不按 0 冒充免费"）
}

// SourceInfo 描述当前目录数据的来源与新鲜度，供 Admin API 展示。
type SourceInfo struct {
	Source    string    // "embedded" 或 "file"；Parse 直接得到的目录没有来源信息，为空
	FetchedAt time.Time // embedded：快照抓取时间（见 BuiltinFetchedAt）；file：缓存记录的抓取时间
	Providers int       // provider 数
	Models    int       // 模型条目数
}

const (
	sourceEmbedded = "embedded"
	sourceFile     = "file"

	// maxDocumentSize 是一份 api.json 的体积上限（下载体、解压结果都受它约束）。
	// 当前快照约 6.7 MB，64 MiB 只为防止异常响应或 gzip 炸弹吃光内存。
	maxDocumentSize = 64 << 20
)

var (
	errEmptyDocument = errors.New("modelcatalog: document is empty")
	errNotObject     = errors.New("modelcatalog: top-level value is not a JSON object")
	errTrailingData  = errors.New("modelcatalog: unexpected data after top-level object")
)

// Catalog 是解析完成的只读目录：构造好之后不再修改，可以被多个 goroutine 同时使用。
type Catalog struct {
	source    string
	fetchedAt time.Time
	providers []catalogProvider // 按 id 升序
	models    []Entry           // 每个 provider 的模型连续存放，段内按 ModelID 升序
}

type catalogProvider struct {
	id          string
	first, last int // models[first:last] 属于该 provider
	// api 是上游 api 字段归一化后的地址。上游 api 缺省、为 null 或不是可解析的
	// http(s) 地址时 hasAPI 为 false：这种 provider 只能显式绑定，无法从 baseURL 推断。
	hasAPI bool
	api    endpoint
}

type endpoint struct {
	scheme string // 小写，http / https
	host   string // 小写；缺省端口已补成 scheme 的默认端口
	path   string // 去掉尾部 "/"，空路径为 "/"
}

// Parse 解析 models.dev api.json。空文档或顶层不是对象时返回 error。
//
// 解析直接落到紧凑的类型化结构上，不保留通用 map；解析完成后 Catalog 只读。
// Parse 得到的目录没有来源信息（Info().Source 为空），来源由 LoadBuiltin / LoadFile 标注。
func Parse(data []byte) (*Catalog, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if errors.Is(err, io.EOF) {
		return nil, errEmptyDocument
	}
	if err != nil {
		return nil, invalidJSON(err)
	}
	if tok != json.Delim('{') {
		return nil, errNotObject
	}

	c := &Catalog{}
	// 逐个字段读完每个 provider：只取出 api 和 models，其余字段原地跳过。整段复制成
	// RawMessage 再解一次会让同一批字节被多扫几遍，provider 最大有 400 KB。
	for dec.More() {
		id, err := nextKey(dec)
		if err != nil {
			return nil, invalidJSON(err)
		}
		if err := c.addProvider(dec, id); err != nil {
			return nil, invalidJSON(err)
		}
	}
	if _, err := dec.Token(); err != nil { // 结尾的 '}'；文档在这里被截断会报错
		return nil, invalidJSON(err)
	}
	// 顶层对象之后不允许再有任何内容：被拼接、多出尾巴的缓存或下载都算损坏，不能当成功。
	if _, err := dec.Token(); err == nil {
		return nil, errTrailingData
	} else if !errors.Is(err, io.EOF) {
		return nil, invalidJSON(err)
	}

	slices.SortStableFunc(c.providers, func(a, b catalogProvider) int { return strings.Compare(a.id, b.id) })
	for _, p := range c.providers {
		segment := c.models[p.first:p.last]
		slices.SortStableFunc(segment, func(a, b Entry) int { return strings.Compare(a.ModelID, b.ModelID) })
	}
	return c, nil
}

// ResolveProvider 把网关里的一个 provider 映射到目录里的 provider id。
//
// explicitID 非空时只做精确匹配：显式绑定到了目录里不存在的 provider 必须返回 false，
// 不能悄悄退回去按 baseURL 猜测。否则从 baseURL 推断，分两步：
//
//   - 在 scheme、host（端口按 scheme 默认端口归一）都相同的 provider 里，选 api 路径
//     是 baseURL 路径前缀里最长的那个（按路径段比较，"/v1" 不算 "/v10" 的前缀）；
//     多个一样长时取 id 最小的。
//   - baseURL 写得比目录里的 api 短（常见的是只写了主机名）时，只有该主机下恰好只有
//     一个 provider 的 api 落在 baseURL 路径之下才认。候选多于一个说明光靠地址分不清
//     （按量与套餐共用一个主机就是这种情况），必须显式绑定。
//
// 两步都落空、baseURL 非法或 provider 没有 api 地址时返回 false。
func (c *Catalog) ResolveProvider(baseURL, explicitID string) (providerID string, ok bool) {
	if c == nil {
		return "", false
	}
	if explicitID != "" {
		if _, found := c.findProvider(explicitID); found {
			return explicitID, true
		}
		return "", false
	}
	base, ok := parseEndpoint(baseURL)
	if !ok {
		return "", false
	}
	best := -1
	for i, p := range c.providers {
		if !p.hasAPI || p.api.scheme != base.scheme || p.api.host != base.host {
			continue
		}
		// providers 已按 id 升序：只有严格更长才替换，路径相同的平局自然留给 id 最小者。
		if pathHasPrefix(base.path, p.api.path) && (best < 0 || len(p.api.path) > len(c.providers[best].api.path)) {
			best = i
		}
	}
	if best < 0 {
		best = c.resolveShallowBase(base)
	}
	if best < 0 {
		return "", false
	}
	return c.providers[best].id, true
}

// resolveShallowBase 处理 baseURL 路径比目录 api 路径短的情况：同主机下 api 落在
// baseURL 之下的 provider 恰好只有一个时返回它，否则返回 -1。
func (c *Catalog) resolveShallowBase(base endpoint) int {
	found, candidates := -1, 0
	for i, p := range c.providers {
		if !p.hasAPI || p.api.scheme != base.scheme || p.api.host != base.host || !pathHasPrefix(p.api.path, base.path) {
			continue
		}
		found, candidates = i, candidates+1
	}
	if candidates != 1 {
		return -1
	}
	return found
}

// Lookup 按 provider id 和模型 id 精确查找。provider 或模型不存在时返回 false。
func (c *Catalog) Lookup(providerID, modelID string) (Entry, bool) {
	if c == nil {
		return Entry{}, false
	}
	p, found := c.findProvider(providerID)
	if !found {
		return Entry{}, false
	}
	i, found := slices.BinarySearchFunc(c.models[p.first:p.last], modelID, func(e Entry, id string) int {
		return strings.Compare(e.ModelID, id)
	})
	if !found {
		return Entry{}, false
	}
	e := c.models[p.first+i]
	// InputModalities 指向目录内部的切片，复制一份，调用方改不到目录本身。
	e.InputModalities = append([]string(nil), e.InputModalities...)
	return e, true
}

// Info 返回目录的来源、抓取时间和条目数。
func (c *Catalog) Info() SourceInfo {
	if c == nil {
		return SourceInfo{}
	}
	return SourceInfo{
		Source:    c.source,
		FetchedAt: c.fetchedAt,
		Providers: len(c.providers),
		Models:    len(c.models),
	}
}

func (c *Catalog) findProvider(id string) (catalogProvider, bool) {
	i, found := slices.BinarySearchFunc(c.providers, id, func(p catalogProvider, id string) int {
		return strings.Compare(p.id, id)
	})
	if !found {
		return catalogProvider{}, false
	}
	return c.providers[i], true
}

// addProvider 读取 dec 处一个 provider 的值（开头的 token 尚未消费）并登记它。
// 值不是对象时整个 provider 跳过；其中 models 不是对象时只跳过 models 字段。
func (c *Catalog) addProvider(dec *json.Decoder, id string) error {
	first := len(c.models)
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok != json.Delim('{') {
		return skipArrayTail(tok, dec)
	}
	var rec catalogProvider
	for dec.More() {
		key, err := nextKey(dec)
		if err != nil {
			return err
		}
		switch key {
		case "api":
			var api flexString
			if err := dec.Decode(&api); err != nil {
				return err
			}
			rec.api, rec.hasAPI = parseEndpoint(string(api))
		case "models":
			if err := c.addModels(dec, id); err != nil {
				return err
			}
		default:
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return err
			}
		}
	}
	if _, err := dec.Token(); err != nil { // 结尾的 '}'
		return err
	}
	rec.id, rec.first, rec.last = id, first, len(c.models)
	c.providers = append(c.providers, rec)
	return nil
}

// addModels 读取 dec 处 models 字段的值（开头的 token 尚未消费），把其中的模型追加到
// c.models。models 不是对象时只跳过这个字段；其中不是对象的条目也只跳过该条目。
func (c *Catalog) addModels(dec *json.Decoder, providerID string) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok != json.Delim('{') {
		return skipArrayTail(tok, dec)
	}
	for dec.More() {
		modelID, err := nextKey(dec)
		if err != nil {
			return err
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		var m rawModel
		if decodeObject(raw, &m) {
			c.models = append(c.models, newEntry(providerID, modelID, m))
		}
	}
	_, err = dec.Token() // 结尾的 '}'
	return err
}

// skipArrayTail 用在"刚读出的值不是对象"之后：字面量已被读完，什么都不用做；数组才需要
// 一直读到与开头的 '[' 配对的 ']'。
func skipArrayTail(opening json.Token, dec *json.Decoder) error {
	if opening != json.Delim('[') {
		return nil
	}
	for depth := 1; depth > 0; {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch tok {
		case json.Delim('['), json.Delim('{'):
			depth++
		case json.Delim(']'), json.Delim('}'):
			depth--
		}
	}
	return nil
}

// nextKey 读取对象里的下一个键。调用前应已确认 dec.More()。
func nextKey(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	key, ok := tok.(string)
	if !ok {
		return "", fmt.Errorf("modelcatalog: object key is %T, not string", tok)
	}
	return key, nil
}

func invalidJSON(err error) error {
	return fmt.Errorf("modelcatalog: invalid JSON: %w", err)
}

// endpoint 处理

// parseEndpoint 把 base URL / 上游 api 地址归一成可比较的 endpoint：scheme 只认
// http/https（不区分大小写），host 小写，缺省端口补成 scheme 默认端口，path 去掉尾部
// "/"（空路径视为 "/"）。query、fragment、userinfo 不参与匹配。
func parseEndpoint(raw string) (endpoint, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return endpoint{}, false
	}
	var port string
	switch u.Scheme {
	case "http":
		port = "80"
	case "https":
		port = "443"
	default:
		return endpoint{}, false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return endpoint{}, false
	}
	if explicit := u.Port(); explicit != "" {
		port = explicit
	}
	return endpoint{scheme: u.Scheme, host: net.JoinHostPort(host, port), path: normalizePath(u.Path)}, true
}

func normalizePath(path string) string {
	if path = strings.TrimRight(path, "/"); path == "" {
		return "/"
	}
	return path
}

// pathHasPrefix 报告 candidate 是否按路径段覆盖 base："/api/paas/v4" 覆盖
// "/api/paas/v4/chat/completions"，但 "/v1" 不覆盖 "/v10/x"。
func pathHasPrefix(base, candidate string) bool {
	return candidate == "/" || base == candidate || strings.HasPrefix(base, candidate+"/")
}

// 宽松解码
//
// 上游 schema 不受我们控制：数字理论上可能变成字符串，字段类型可能调整。解码只落在
// 下面这些紧凑的类型上，不保留通用 map；每个类型各自容错，保证"类型不对只丢这一个
// 字段，绝不 panic"。它们只在解析期间存在，Parse 结束即丢弃。

// rawModel 只声明用得到的字段，其余字段被 encoding/json 直接跳过。
// 嵌套对象先留在 RawMessage 里，再由 decodeObject 按"是不是对象"分别解码。
type rawModel struct {
	Cost       json.RawMessage `json:"cost"`
	Limit      json.RawMessage `json:"limit"`
	Modalities json.RawMessage `json:"modalities"`
	Reasoning  flexBool        `json:"reasoning"`
	ToolCall   flexBool        `json:"tool_call"`
	Release    flexDate        `json:"release_date"`
}

// decodeObject 在 raw 是 JSON 对象时把它解码进 dst 并返回 true；不是对象（缺省、null、
// 其他类型）时 dst 保持零值并返回 false，不报错——是否整条跳过由调用方决定。
//
// dst 必须是不带 UnmarshalJSON 的普通结构体指针（其字段可以带）：否则会绕回这里无限递归。
func decodeObject(raw json.RawMessage, dst any) bool {
	if firstByte(raw) != '{' {
		return false
	}
	// raw 取自已通过语法校验的文档，dst 的字段又都是宽松类型，正常情况下不会失败。
	return json.Unmarshal(raw, dst) == nil
}

// firstByte 返回 JSON 值的第一个字节（跳过空白）；空数据返回 0。
func firstByte(data []byte) byte {
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 {
		return trimmed[0]
	}
	return 0
}

// flexNumber 接受 JSON 数字或数字字符串。其他类型、非有限值、负数一律当作缺失
// （0 = 未知）：价格和 token 上限没有负数的含义，NaN/Inf 更不能进入计费。
type flexNumber float64

func (n *flexNumber) UnmarshalJSON(data []byte) error {
	*n = 0
	var text string
	switch firstByte(data) {
	case '"':
		if json.Unmarshal(data, &text) != nil {
			return nil
		}
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		text = string(data)
	default: // null / true / false / 对象 / 数组
		return nil
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return nil
	}
	*n = flexNumber(f)
	return nil
}

// tokens 把 token 上限转成 int：小数截断，超出 int 范围时钳到 MaxInt，避免溢出。
func (n flexNumber) tokens() int {
	if n < 1 {
		return 0
	}
	if float64(n) >= float64(math.MaxInt) {
		return math.MaxInt
	}
	return int(n)
}

// flexBool 接受布尔值，也接受 "true"/"false" 这类字符串写法；其余当作 false。
type flexBool bool

func (b *flexBool) UnmarshalJSON(data []byte) error {
	*b = false
	switch string(data) {
	case "true":
		*b = true
	case "false", "null":
	default:
		if text, ok := decodeJSONString(data); ok {
			if v, err := strconv.ParseBool(strings.TrimSpace(text)); err == nil {
				*b = flexBool(v)
			}
		}
	}
	return nil
}

// flexString 接受字符串，其他类型当作缺失（空串）。
type flexString string

func (s *flexString) UnmarshalJSON(data []byte) error {
	text, _ := decodeJSONString(data)
	*s = flexString(text)
	return nil
}

// decodeJSONString 在 data 是 JSON 字符串时解码并返回它，其余类型返回 false。
func decodeJSONString(data []byte) (string, bool) {
	var text string
	if firstByte(data) != '"' || json.Unmarshal(data, &text) != nil {
		return "", false
	}
	return text, true
}

// flexDate 接受 YYYY-MM-DD，以及上游少量只精确到月的 YYYY-MM；无法解析的值当作缺失。
type flexDate string

func (d *flexDate) UnmarshalJSON(data []byte) error {
	*d = ""
	text, _ := decodeJSONString(data)
	for _, layout := range [...]string{"2006-01-02", "2006-01"} {
		if _, err := time.Parse(layout, text); err == nil {
			*d = flexDate(text)
			return nil
		}
	}
	return nil
}

// modalityList 接受字符串数组：跳过非字符串成员、空成员和目录词表之外的未知值，其余
// 保持上游顺序。未知值不透传，是因为这份列表会被原样写进网关的 input_modalities。
type modalityList []string

func (l *modalityList) UnmarshalJSON(data []byte) error {
	*l = nil
	if firstByte(data) != '[' {
		return nil
	}
	var items []flexString
	if json.Unmarshal(data, &items) != nil {
		return nil
	}
	for _, item := range items {
		if v := knownModality(string(item)); v != "" {
			*l = append(*l, v)
		}
	}
	return nil
}

// modalityNames 是目录里出现过的五种输入模态。查表既挡掉未知词汇，又把结果换成规范
// 写法的字面量：目录里不保留每个模型各自解码出来的那一份字符串。
var modalityNames = map[string]string{"text": "text", "image": "image", "audio": "audio", "video": "video", "pdf": "pdf"}

// knownModality 把输入模态规范成目录词表里的写法（忽略大小写和首尾空白）；词表之外返回空串。
func knownModality(s string) string {
	return modalityNames[strings.ToLower(strings.TrimSpace(s))]
}

func newEntry(providerID, modelID string, m rawModel) Entry {
	var cost struct {
		Input      flexNumber `json:"input"`
		Output     flexNumber `json:"output"`
		CacheRead  flexNumber `json:"cache_read"`
		CacheWrite flexNumber `json:"cache_write"`
	}
	var limit struct {
		Context flexNumber `json:"context"`
		Output  flexNumber `json:"output"`
	}
	var modalities struct {
		Input modalityList `json:"input"`
	}
	// cost / limit / modalities 不是对象时，对应字段保持零值（= 未知）。
	decodeObject(m.Cost, &cost)
	decodeObject(m.Limit, &limit)
	decodeObject(m.Modalities, &modalities)

	e := Entry{
		ProviderID:      providerID,
		ModelID:         modelID,
		Released:        string(m.Release),
		Reasoning:       bool(m.Reasoning),
		ToolCall:        bool(m.ToolCall),
		InputModalities: []string(modalities.Input),
		ContextTokens:   limit.Context.tokens(),
		OutputTokens:    limit.Output.tokens(),
		InputPerM:       float64(cost.Input),
		OutputPerM:      float64(cost.Output),
		CacheReadPerM:   float64(cost.CacheRead),
		CacheWritePerM:  float64(cost.CacheWrite),
	}
	// 套餐类模型四项全 0 表示上游没有按量价格，不能当成免费。
	e.HasPrice = e.InputPerM > 0 || e.OutputPerM > 0
	return e
}
