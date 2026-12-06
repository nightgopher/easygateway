package provider

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// errYAMLLayout 表示原文的写法没法原位修改（例如链成员写成了多行文本）。这不是
// 「文件坏了」：加载照常，只是这一次写回被拒绝，文件与运行时都保持不变。
var errYAMLLayout = errors.New("providers.yaml uses a layout that cannot be edited in place")

// yamlEditor 对 providers.yaml 做文本级修改。yaml 节点树只用来定位行列号，输出仍以
// 原文的行为单位拼接：被改的那几行重写，其余字节（注释、空行、对齐、键序、引号写法）
// 原样保留。
//
// 不走「解析 → 改节点 → 整文件重新编码」：yaml.v3 的编码器会吞掉相邻条目之间的空行、
// 把行尾注释改挂到别处再挪位、丢掉列对齐。真实配置里这些写法到处都是，一次重排就会
// 把用户手工维护的注释搅乱。
type yamlEditor struct {
	root   *yaml.Node
	lines  []string // 不含行尾换行符
	eol    string
	final  bool // 原文以换行结尾
	indent int  // 新写内容每层的缩进宽度
}

// editYAML 用 edit 对原文做文本级修改并返回新内容。
func editYAML(original []byte, edit func(*yamlEditor) error) ([]byte, error) {
	editor, err := newYAMLEditor(original)
	if err != nil {
		return nil, err
	}
	if err := edit(editor); err != nil {
		return nil, err
	}
	return editor.bytes(), nil
}

func newYAMLEditor(data []byte) (*yamlEditor, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("configuration must be a YAML mapping")
	}
	eol := "\n"
	if bytes.Contains(data, []byte("\r\n")) {
		eol = "\r\n"
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	final := strings.HasSuffix(text, "\n")
	if final {
		lines = lines[:len(lines)-1]
	}
	return &yamlEditor{root: doc.Content[0], lines: lines, eol: eol, final: final, indent: detectYAMLIndent(data)}, nil
}

func (e *yamlEditor) bytes() []byte {
	var out bytes.Buffer
	for i, line := range e.lines {
		if i > 0 {
			out.WriteString(e.eol)
		}
		out.WriteString(line)
	}
	if e.final && len(e.lines) > 0 {
		out.WriteString(e.eol)
	}
	return out.Bytes()
}

// line 返回第 n 行（1 起）；越界时返回空串。
func (e *yamlEditor) line(n int) string {
	if n < 1 || n > len(e.lines) {
		return ""
	}
	return e.lines[n-1]
}

// insertLines 把 lines 插到第 after 行（1 起）之后；after 为 0 表示插到文件开头。
func (e *yamlEditor) insertLines(after int, lines []string) error {
	if after < 0 || after > len(e.lines) {
		return errYAMLLayout
	}
	out := make([]string, 0, len(e.lines)+len(lines))
	out = append(out, e.lines[:after]...)
	out = append(out, lines...)
	out = append(out, e.lines[after:]...)
	e.lines = out
	return nil
}

// replaceLines 把第 start 到 end 行（都含，1 起）换成 lines。
func (e *yamlEditor) replaceLines(start, end int, lines []string) error {
	if start < 1 || end < start-1 || end > len(e.lines) {
		return errYAMLLayout
	}
	out := make([]string, 0, len(e.lines)-(end-start+1)+len(lines))
	out = append(out, e.lines[:start-1]...)
	out = append(out, lines...)
	out = append(out, e.lines[end:]...)
	e.lines = out
	return nil
}

// verifyEditedConfig 确认改完的文本读出来就是刚校验过、准备应用的那份配置。文本
// 拼接与内存里的修改是两条路径，万一不一致，宁可这次编辑失败也不把错的写进文件。
func verifyEditedConfig(next []byte, cfg *ProvidersConfig) error {
	parsed, err := parseProvidersConfig(next)
	if err != nil {
		return fmt.Errorf("edited providers.yaml does not load: %w", err)
	}
	if !sameChainMap(parsed.Chains, cfg.Chains) || !sameChainMap(parsed.Profiles, cfg.Profiles) {
		return errors.New("edited providers.yaml does not match the validated configuration; nothing was written")
	}
	if !sameStrings(parsed.CORS.AllowedOrigins, cfg.CORS.AllowedOrigins) {
		return errors.New("edited providers.yaml does not match the validated CORS origins; nothing was written")
	}
	return nil
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// sameChainMap 逐项比较两组链（或方案）：成员顺序也算，空映射与 nil 视为相同。
func sameChainMap[V ~[]string | map[string][]string](a, b map[string]V) bool {
	if len(a) != len(b) {
		return false
	}
	for name, members := range a {
		other, ok := b[name]
		if !ok {
			return false
		}
		switch x := any(members).(type) {
		case []string:
			if !sameStrings(x, any(other).([]string)) {
				return false
			}
		case map[string][]string:
			if !sameChainMap(x, any(other).(map[string][]string)) {
				return false
			}
		}
	}
	return true
}

// yamlMapEntry 返回映射里 key 对应的键节点与值节点；没有这个键时两者都是 nil。
func yamlMapEntry(mapping *yaml.Node, key string) (*yaml.Node, *yaml.Node) {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i], mapping.Content[i+1]
		}
	}
	return nil, nil
}

// isNullNode 报告节点是不是「只有键、没有值」留下的空值。
func isNullNode(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && (n.Tag == "!!null" || n.Value == "")
}

// nodeEndLine 返回节点内容占到的最后一行（1 起）。块式文本（| 与 >）按行数往后延。
func nodeEndLine(n *yaml.Node) int {
	end := n.Line
	if n.Kind == yaml.ScalarNode && (n.Style == yaml.LiteralStyle || n.Style == yaml.FoldedStyle) {
		end += strings.Count(n.Value, "\n")
		if n.Value != "" && !strings.HasSuffix(n.Value, "\n") {
			end++
		}
	}
	for _, child := range n.Content {
		if childEnd := nodeEndLine(child); childEnd > end {
			end = childEnd
		}
	}
	return end
}

// byteIndex 把 yaml 报告的列号（1 起）换算成该行的字节下标。列号按字符计，中文注释
// 或中文键名出现在同一行时，它与字节下标并不相等。
func byteIndex(line string, column int) int {
	if column < 1 {
		return -1
	}
	index := 0
	for count := 1; count < column && index < len(line); count++ {
		_, size := utf8.DecodeRuneInString(line[index:])
		index += size
	}
	if index < len(line) && !utf8.RuneStart(line[index]) {
		return -1
	}
	return index
}

// setSequence 把映射里 key 对应的序列换成 values，保持它原来的块式 / 流式写法。
// 键不存在或值为空时，在所在映射里按块式补写。
func (e *yamlEditor) setSequence(mapping *yaml.Node, key string, values []string) error {
	keyNode, value := yamlMapEntry(mapping, key)
	if value == nil {
		return e.insertSequenceEntry(mapping, key, values)
	}
	if value.Kind != yaml.SequenceNode {
		if isNullNode(value) {
			return e.insertSequenceAfterKey(keyNode, values)
		}
		return fmt.Errorf("%w: %s is not a sequence", errYAMLLayout, key)
	}
	if value.Style == yaml.FlowStyle {
		return e.setFlowSequence(value, values)
	}
	return e.setBlockSequence(keyNode, value, values)
}

// setFlowSequence 替换一个流式序列（[a, b]）。它写在键的同一行，也可能跨行；替换后
// 收成一行，前缀（键与冒号）和后面的行尾注释保留。
func (e *yamlEditor) setFlowSequence(seq *yaml.Node, values []string) error {
	if seq.Line < 1 || seq.Line > len(e.lines) {
		return errYAMLLayout
	}
	startLine, start := seq.Line-1, byteIndex(e.lines[seq.Line-1], seq.Column)
	if start < 0 || start >= len(e.lines[startLine]) || e.lines[startLine][start] != '[' {
		return fmt.Errorf("%w: sequence is not where the parser placed it", errYAMLLayout)
	}
	endLine, end, ok := flowEnd(e.lines, startLine, start)
	if !ok {
		return fmt.Errorf("%w: unterminated flow sequence", errYAMLLayout)
	}
	text, err := renderFlowSequence(values)
	if err != nil {
		return err
	}
	merged := e.lines[startLine][:start] + text + e.lines[endLine][end+1:]
	return e.replaceLines(seq.Line, endLine+1, []string{merged})
}

// flowEnd 从 lines[l][c] 的 '[' 出发找到配对的 ']'，返回它的行与字节下标。引号里的
// 括号不算，# 后面到行尾的内容按注释跳过。
func flowEnd(lines []string, l, c int) (int, int, bool) {
	depth := 0
	var quote byte
	for i := l; i < len(lines); i++ {
		for j := c; j < len(lines[i]); j++ {
			ch := lines[i][j]
			if quote != 0 {
				switch {
				case ch == '\\' && quote == '"':
					j++
				case ch == quote:
					if quote == '\'' && j+1 < len(lines[i]) && lines[i][j+1] == '\'' {
						j++
						continue
					}
					quote = 0
				}
				continue
			}
			switch ch {
			case '\'', '"':
				quote = ch
			case '#':
				j = len(lines[i])
			case '[', '{':
				depth++
			case ']', '}':
				depth--
				if depth == 0 {
					return i, j, true
				}
			}
		}
		c = 0
	}
	return 0, 0, false
}

// setBlockSequence 替换一个块式序列（每行一个条目）。
//
// 每个成员带着自己那一行走：行尾注释跟着成员移动，引号写法不变。条目之间的独立
// 注释与空行留在原位置。新增的成员接在最后一个条目之后，沿用它的缩进与写法；
// 删掉的成员带走自己那一行。新序列为空时，块式写不出空序列，把 [] 放回键行。
func (e *yamlEditor) setBlockSequence(keyNode, seq *yaml.Node, values []string) error {
	if len(seq.Content) == 0 {
		return e.insertSequenceAfterKey(keyNode, values)
	}
	original := map[string]string{} // 成员值 -> 它原来那一行
	for _, item := range seq.Content {
		if item.Kind != yaml.ScalarNode || item.Style == yaml.LiteralStyle || item.Style == yaml.FoldedStyle {
			return fmt.Errorf("%w: a member of %s is written as a multi-line value", errYAMLLayout, keyNode.Value)
		}
		line := e.line(item.Line)
		start := byteIndex(line, item.Column)
		if start < 2 || start > len(line) || !strings.HasSuffix(line[:start], "- ") || strings.TrimLeft(line[:start-2], " ") != "" {
			return fmt.Errorf("%w: a member of %s is not laid out as one item per line", errYAMLLayout, keyNode.Value)
		}
		original[item.Value] = line
	}
	first, last := seq.Content[0].Line, seq.Content[len(seq.Content)-1].Line
	itemAt := map[int]*yaml.Node{}
	for _, item := range seq.Content {
		itemAt[item.Line] = item
	}

	out := make([]string, 0, len(e.lines)+len(values))
	out = append(out, e.lines[:first-1]...)
	next := 0
	for line := first; line <= last; line++ {
		item, isItem := itemAt[line]
		if !isItem {
			// 条目之间的注释与空行留在原位。
			out = append(out, e.lines[line-1])
			continue
		}
		if next >= len(values) {
			continue
		}
		text, err := e.memberLine(item, values[next], original)
		if err != nil {
			return err
		}
		out = append(out, text)
		next++
	}
	for ; next < len(values); next++ {
		text, err := e.memberLine(seq.Content[len(seq.Content)-1], values[next], original)
		if err != nil {
			return err
		}
		out = append(out, text)
	}
	out = append(out, e.lines[last:]...)
	e.lines = out

	if len(values) == 0 {
		line, err := e.keyOnlyLine(keyNode)
		if err != nil {
			return err
		}
		e.lines[keyNode.Line-1] = line + " []"
	}
	return nil
}

// memberLine 给出成员 value 在 item 位置上的那一行：原来就有这一行时原样返回
// （行尾注释、引号写法都不动），否则按 item 的缩进与写法新写一行。
func (e *yamlEditor) memberLine(item *yaml.Node, value string, original map[string]string) (string, error) {
	if line, ok := original[value]; ok {
		return line, nil
	}
	line := e.line(item.Line)
	start := byteIndex(line, item.Column)
	if start < 0 || start > len(line) {
		return "", errYAMLLayout
	}
	text, err := renderScalar(value, item.Style)
	if err != nil {
		return "", err
	}
	return line[:start] + text, nil
}

// keyOnlyLine 把键行整理成「键:」加可能的行尾注释，去掉与键同行的空值（null）。
// 空值节点的行号并不可靠（可能落在下一个记号上），所以一律以键节点定位。
func (e *yamlEditor) keyOnlyLine(keyNode *yaml.Node) (string, error) {
	line := e.line(keyNode.Line)
	start := byteIndex(line, keyNode.Column)
	if start < 0 || start > len(line) {
		return "", errYAMLLayout
	}
	colon := strings.Index(line[start:], ":")
	if colon < 0 {
		return "", errYAMLLayout
	}
	at := start + colon + 1
	rest := line[at:]
	comment := strings.Index(rest, "#")
	if comment < 0 {
		return line[:at], nil
	}
	// 冒号与 # 之间只可能是空值记号；去掉它（连同它前面的空白），记号与注释之间
	// 的原有间距保留。
	kept := rest[:comment]
	for _, token := range []string{"null", "~"} {
		if strings.TrimSpace(kept) == token {
			if i := strings.Index(kept, token); i >= 0 {
				kept = kept[i+len(token):]
			}
		}
	}
	if strings.TrimSpace(kept) != "" {
		return line[:at], nil
	}
	return line[:at] + kept + rest[comment:], nil
}

// insertSequenceEntry 在映射末尾新增「key: 序列」，按块式书写。映射为空或是流式
// 写法时无从得知缩进，拒绝修改。
func (e *yamlEditor) insertSequenceEntry(mapping *yaml.Node, key string, values []string) error {
	if mapping.Kind != yaml.MappingNode || mapping.Style == yaml.FlowStyle || len(mapping.Content) == 0 {
		return fmt.Errorf("%w: %s cannot be added to an empty mapping", errYAMLLayout, key)
	}
	lines, err := e.sequenceLines(mapping.Content[0].Column-1, key, values)
	if err != nil {
		return err
	}
	return e.insertLines(nodeEndLine(mapping), lines)
}

// sequenceLines 渲染一个块式序列条目：键行，加上每行一个成员。
func (e *yamlEditor) sequenceLines(indent int, key string, values []string) ([]string, error) {
	name, err := renderScalar(key, 0)
	if err != nil {
		return nil, err
	}
	lines := []string{strings.Repeat(" ", indent) + name + ":"}
	if len(values) == 0 {
		lines[0] += " []"
		return lines, nil
	}
	items, err := e.itemLines(indent+e.indent, values, 0)
	if err != nil {
		return nil, err
	}
	return append(lines, items...), nil
}

// insertSequenceAfterKey 在「只有键、值为空」的键行之后写入成员；新序列为空时把 []
// 放回键行。
func (e *yamlEditor) insertSequenceAfterKey(keyNode *yaml.Node, values []string) error {
	line, err := e.keyOnlyLine(keyNode)
	if err != nil {
		return err
	}
	index := keyNode.Line - 1
	if len(values) == 0 {
		e.lines[index] = line + " []"
		return nil
	}
	items, err := e.itemLines(keyNode.Column-1+e.indent, values, 0)
	if err != nil {
		return err
	}
	e.lines[index] = line
	return e.insertLines(keyNode.Line, items)
}

func (e *yamlEditor) itemLines(indent int, values []string, style yaml.Style) ([]string, error) {
	prefix := strings.Repeat(" ", indent) + "- "
	lines := make([]string, 0, len(values))
	for _, value := range values {
		text, err := renderScalar(value, style)
		if err != nil {
			return nil, err
		}
		lines = append(lines, prefix+text)
	}
	return lines, nil
}

// setProfile 写入 profiles.<name>。段不存在时在文件末尾新建；方案不存在时追加在
// 段末尾；已存在时只替换它的值，键行（含行尾注释）保留。
func (e *yamlEditor) setProfile(name string, chains map[string][]string) error {
	profilesKey, profiles := yamlMapEntry(e.root, "profiles")
	if profilesKey == nil {
		return e.appendProfileSection(name, chains)
	}
	if profiles.Kind != yaml.MappingNode || profiles.Style == yaml.FlowStyle || len(profiles.Content) == 0 {
		if !isNullNode(profiles) {
			return fmt.Errorf("%w: profiles is not a block mapping", errYAMLLayout)
		}
		entry, err := e.profileLines(profilesKey.Column-1+e.indent, name, chains)
		if err != nil {
			return err
		}
		return e.insertLines(profilesKey.Line, entry)
	}
	entry, err := e.profileLines(profiles.Content[0].Column-1, name, chains)
	if err != nil {
		return err
	}
	nameKey, value := yamlMapEntry(profiles, name)
	if nameKey == nil {
		return e.insertLines(nodeEndLine(profiles), entry)
	}
	if value.Kind != yaml.MappingNode || value.Style == yaml.FlowStyle {
		if !isNullNode(value) {
			return fmt.Errorf("%w: profile %s is not a block mapping", errYAMLLayout, name)
		}
		return e.insertLines(nameKey.Line, entry[1:])
	}
	// 键行保留，值（各条链）整体替换。
	return e.replaceLines(value.Line, nodeEndLine(value), entry[1:])
}

// profileLines 渲染一个方案条目：键行，加上每条链的键行与成员。
func (e *yamlEditor) profileLines(indent int, name string, chains map[string][]string) ([]string, error) {
	key, err := renderScalar(name, 0)
	if err != nil {
		return nil, err
	}
	lines := []string{strings.Repeat(" ", indent) + key + ":"}
	for _, chain := range sortedKeys(chains) {
		part, err := e.sequenceLines(indent+e.indent, chain, chains[chain])
		if err != nil {
			return nil, err
		}
		lines = append(lines, part...)
	}
	return lines, nil
}

// appendProfileSection 在文件末尾新建 profiles 段：插在最后一个非空行之后，与前面
// 空一行；原文末尾的空行仍然留在最后。
func (e *yamlEditor) appendProfileSection(name string, chains map[string][]string) error {
	entry, err := e.profileLines(e.indent, name, chains)
	if err != nil {
		return err
	}
	at := len(e.lines)
	for at > 0 && strings.TrimSpace(e.lines[at-1]) == "" {
		at--
	}
	block := []string{"profiles:"}
	if at > 0 {
		block = append([]string{""}, block...)
	}
	block = append(block, entry...)
	if err := e.insertLines(at, block); err != nil {
		return err
	}
	e.final = true
	return nil
}

// removeProfile 删除 profiles.<name>：键行、它的值，以及紧贴键上方、确实属于这个键的
// 注释块。它是最后一个方案时，连 profiles 段一起移除。
func (e *yamlEditor) removeProfile(name string) error {
	profilesKey, profiles := yamlMapEntry(e.root, "profiles")
	if profilesKey == nil {
		return fmt.Errorf("%w: %s", ErrProfileNotFound, name)
	}
	nameKey, value := yamlMapEntry(profiles, name)
	if nameKey == nil {
		return fmt.Errorf("%w: %s", ErrProfileNotFound, name)
	}
	start, end := e.headStart(nameKey, nameKey.Line), nameKey.Line
	if !isNullNode(value) {
		end = nodeEndLine(value)
	}
	if len(profiles.Content) == 2 {
		// 最后一个方案：连 profiles 段一起移除。新建这个段时在前面空过一行，删完
		// 把交界处收成一个空行；段在中间、下面紧跟别的内容时，上面那个空行是
		// 原本分隔两段的，保留。
		start = e.headStart(profilesKey, profilesKey.Line)
		aboveBlank := start > 1 && strings.TrimSpace(e.lines[start-2]) == ""
		belowBlank := end < len(e.lines) && strings.TrimSpace(e.lines[end]) == ""
		if aboveBlank && (belowBlank || end >= len(e.lines)) {
			start--
		}
	} else if end < len(e.lines) && strings.TrimSpace(e.lines[end]) == "" && (start <= 1 || strings.TrimSpace(e.lines[start-2]) == "") {
		// 否则只带走紧跟着的那个空行，免得删完留下连续空行。
		end++
	}
	return e.replaceLines(start, end, nil)
}

// headStart 把起点上移到键上方属于它的注释块。yaml 把紧贴键的注释挂在键的
// HeadComment 上；逐行核对文本一致才连同删除，避免误删别处的说明。
func (e *yamlEditor) headStart(key *yaml.Node, start int) int {
	if key.HeadComment == "" {
		return start
	}
	head := strings.Split(key.HeadComment, "\n")
	for i := range head {
		index := start - 2 - i
		if index < 0 || commentText(e.lines[index]) == "" || commentText(e.lines[index]) != commentText(head[len(head)-1-i]) {
			return start
		}
	}
	return start - len(head)
}

// commentText 去掉注释的 # 与首尾空白，便于比较。
func commentText(line string) string {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "#") {
		return ""
	}
	return strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
}

// setAllowedOrigins 写入 cors.allowed_origins。没有 cors 段时新建在 providers 段
// 之前（与样例配置的位置一致），没有 providers 就追加到文件末尾。
func (e *yamlEditor) setAllowedOrigins(origins []string) error {
	corsKey, cors := yamlMapEntry(e.root, "cors")
	if corsKey == nil {
		text, err := renderFlowSequence(origins)
		if err != nil {
			return err
		}
		return e.insertTopLevel([]string{"cors:", strings.Repeat(" ", e.indent) + "allowed_origins: " + text})
	}
	if cors.Kind != yaml.MappingNode || cors.Style == yaml.FlowStyle {
		if !isNullNode(cors) {
			return fmt.Errorf("%w: cors is not a block mapping", errYAMLLayout)
		}
		text, err := renderFlowSequence(origins)
		if err != nil {
			return err
		}
		line, err := e.keyOnlyLine(corsKey)
		if err != nil {
			return err
		}
		e.lines[corsKey.Line-1] = line + " allowed_origins: " + text
		return nil
	}
	return e.setSequence(cors, "allowed_origins", origins)
}

// insertTopLevel 插入一个顶层段：放在 providers 段（连同它上方的注释）之前，后面
// 空一行；没有 providers 时追加到文件末尾。
func (e *yamlEditor) insertTopLevel(block []string) error {
	if providersKey, _ := yamlMapEntry(e.root, "providers"); providersKey != nil {
		// 放在 providers 的说明注释之上，那些注释仍然紧跟它描述的段。
		at := e.headStart(providersKey, providersKey.Line)
		return e.insertLines(at-1, append(append([]string(nil), block...), ""))
	}
	at := len(e.lines)
	for at > 0 && strings.TrimSpace(e.lines[at-1]) == "" {
		at--
	}
	if at > 0 {
		block = append([]string{""}, block...)
	}
	if err := e.insertLines(at, block); err != nil {
		return err
	}
	e.final = true
	return nil
}

// renderScalar 把字符串写成一行 YAML 标量，必要时加引号；引号写法沿用 style。
func renderScalar(value string, style yaml.Style) (string, error) {
	out, err := yaml.Marshal(&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value, Style: style})
	if err != nil {
		return "", err
	}
	text := strings.TrimSuffix(string(out), "\n")
	if strings.Contains(text, "\n") {
		return "", fmt.Errorf("%w: %q is written as a multi-line value", errYAMLLayout, value)
	}
	return text, nil
}

// renderFlowSequence 把字符串序列写成一行流式序列：[a, b]。
func renderFlowSequence(values []string) (string, error) {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		text, err := renderScalar(value, 0)
		if err != nil {
			return "", err
		}
		parts = append(parts, text)
	}
	return "[" + strings.Join(parts, ", ") + "]", nil
}
