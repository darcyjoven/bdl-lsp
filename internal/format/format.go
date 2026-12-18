// Package format 实现 4GL 的保守格式化（P4）。
//
// 用户要求（2026-10-20）：
//   - `.per` **不做任何格式化**（server 层直接拒绝，本包只处理 BDL）；
//   - `.4gl` 关键字大小写可配置：大写 / 小写 / 不变；
//   - 缩进可选 tab 或空格，且可选个数。
//
// 用户追加要求（2026-12-18）：
//  1. 跨行 CALL 的续行（**参数**与 **RETURNING** 都要）比语句首行
//     多缩进一级；
//  2. 字面字符串引号中的内容一个字符都不许动——**跨行字符串**的
//     换行与缩进属于字面量，同样不许动；
//  3. 识别为 **SQL 语句**的部分不做任何格式化（关键字大小写与
//     缩进都不动）。
//
// 设计原则（沿 PLAN §7.3 的"保守"约定）：
//   - 只做两件事：关键字大小写 + 行首缩进。不增删空格、不合并/拆分行、
//     不动逗号/运算符周围的空白——那些会制造大面积 diff；
//   - 字符串、注释、预处理指令的内容绝不改写（关键字改写只作用于
//     语法树里的**匿名 token**，字符串/注释/标识符都是命名节点，
//     天然不在改写范围）；
//   - 缩进按块结构（IF/WHILE/FUNCTION/…的祖先链）计算，
//     多行块注释内部的行不改缩进；
//   - 语法树有 ERROR 时拒绝格式化（返回原文），避免在坏文件上雪上加霜；
//   - 幂等：format(format(x)) == format(x)。
//
// 受保护区域（protectSet）是上述第 2、3 条的落地机制：
//   - 字符串节点：内容与跨行续行都不动；
//   - SQL 语句节点：整条语句（含首行缩进与体部对齐）原样保留；
//   - SQL 游标 FOREACH：只保护 SQL 侧的关键字，体内 BDL 语句照常格式化。
package format

import (
	"bytes"
	"sort"
	"strings"

	ts "github.com/tree-sitter/go-tree-sitter"
)

// Options 是格式化选项（已解析为最终值，auto 在 server 层消解）。
type Options struct {
	// KeywordCase："" / "unchanged" 不改；"upper" 大写；"lower" 小写。
	KeywordCase string
	// IndentUnit 是一个缩进级的字符串（"\t" 或 N 个空格）。
	IndentUnit string
}

// blockNodes 是"内部内容整体缩进一级"的节点类型。
//
// 推导自 tree-sitter-bdl 的 node-types.json 与 Zed indents.scm 的经验；
// 逐类核对过真实语料的排版（CASE/WHEN 的 WHEN 相对 CASE 缩进一级、
// ELSE 与 IF 对齐等，见 format_test.go 的用例）。
//
// 注意两种"对齐"行为的差异（容易搞错）：
//   - when/otherwise 是块节点：WHEN 行在 CASE 内缩进一级，其语句体再一级；
//   - else/catch **不是**块节点但是"回退行"：ELSE 行回到 IF 的层级，
//     其语句体与 IF 的语句体同级。
var blockNodes = map[string]bool{
	// 流程控制
	"if": true, "while": true, "for": true, "foreach": true,
	"try": true, "case": true, "when": true, "otherwise": true,
	// 容器
	"function": true, "main": true, "report": true,
	// 交互块
	"input": true, "display": true, "menu": true, "construct": true,
	"dialog": true, "prompt": true,
	// 声明块与事务
	"record": true, "globals": true, "begin": true,
	// define：单行时 startLine==本行不计（无影响）；跨行时变量
	// 列表行缩进一级（tiptop 风格：DEFINE 后变量行比 DEFINE 多一层）
	"define": true,
	// 交互块内的事件分支（BEFORE/AFTER FIELD、ON ACTION…）
	"branch": true,
	// 报表小节（OUTPUT/FORMAT/ORDER 内部再缩进一级）
	"report_output_section": true, "report_format_section": true,
	"report_order_section": true, "report_control_block": true,
}

// closerKeywords 是"行首命中时回退一级"的关键字。
//
// END 系（END IF/END MENU/END RECORD/END GLOBALS…全部以 END 开头）、
// ELSE、CATCH 回到所属块的层级。WHEN/OTHERWISE 不在此列：
// 它们相对 CASE 缩进一级（见 blockNodes 注释）。
var closerKeywords = map[string]bool{
	"END": true, "ELSE": true, "CATCH": true,
}

// continuationNodes 是"续行"节点类型：语句本身跨行时，后续行相对语句
// 首行多缩进一级。
//
// 需求（2026-12-18）：CALL 语句跨行时，无论续行是**参数**还是
// **RETURNING 子句**，都要比 CALL 首行多缩进一级：
//
//	CALL cl_typst_pdf_node("inventory/cimr500/main.typ",
//	    l_node,sfmt("%1/产销存报表.%2.pdf",g_out,g_shortid))
//	    RETURNING l_file,l_ok
//
// 判定方式：语句节点（call/run）的起始行早于当前行 → 当前行是它的续行。
// 参数与 RETURNING 都是 call/run 的后代，故自动覆盖。
var continuationNodes = map[string]bool{
	"call": true, "run": true,
}

// protectedNodes 是"内容一个字都不许动"的节点类型。
//
// 需求（2026-12-18）：
//   - 字面字符串（含**跨行字符串**）引号内的内容绝不改动——跨行字符串的
//     续行属于字符串内容，重新缩进会改变字面量的值；
//   - SQL 语句体（sql_body / sql_body_in_paren）整体不做任何格式化——
//     SQL 文本由外部扫描器整段捕获，其缩进/对齐是用户刻意排的，
//     重新缩进会破坏可读性。
//
// 判定方式：行首第一个非空白字符落在这些节点内 → 整行保持原样。
var protectedNodes = map[string]bool{
	"string":            true,
	"sql_body":          true,
	"sql_body_in_paren": true,
}

// sqlStatementNodes 是"整条 SQL 语句"的节点类型。
//
// 需求（2026-12-18）：识别为 SQL 语句的部分不做任何格式化——连关键字的
// 大小写都不改（否则 SQL 头是 "SELECT" 而 SQL 体是 "from t1"，半改半不改
// 更糟）。
//
// 这些节点的**整个子树**都受保护：关键字大小写不动，行的缩进也不动
// （保持用户刻意排版的对齐）。
//
// 注意：**不含** `foreach`——FOREACH c1 ... END FOREACH 体内是 BDL 语句，
// 那部分仍要按常规规范化，故它按普通 4GL 块处理。
var sqlStatementNodes = map[string]bool{
	// 静态 SQL
	"select": true, "select_in_paren": true, "insert": true,
	"delete": true, "update": true, "create": true, "alter": true,
	"drop": true, "truncate": true, "lock": true, "unlock": true,
	// SQL 块（SQL ... END SQL）
	"block": true,
	// 动态 SQL / 游标
	"prepare": true, "execute": true, "declare": true,
	"open": true, "fetch": true, "close": true,
	"put": true, "flush": true, "load": true, "unload": true,
	// 数据库与事务
	"schema": true, "rename": true, "set": true,
	"begin": true, "savepoint": true, "commit": true,
	"rollback": true, "release": true,
}

// sqlForeachNode 是 SQL 游标 FOREACH（FOREACH c1 ... END FOREACH）的节点名。
//
// 它整条属于 SQL（头尾关键字不改大小写），但**体内是 BDL 语句**，
// 那部分仍要按常规规范化——故单独处理，见 protectForeach。
const sqlForeachNode = "foreach"

// byteRange 是字节区间（含头不含尾）。
type byteRange struct {
	start, end uint
	// whole 为真表示"整条语句受保护"：连它起始行的行首缩进也保持原样。
	// 为假表示"只保护节点内部的跨行部分"——节点起始行仍按常规缩进
	// （跨行字符串与 SQL 体的首行属于所在语句，不该被冻结）。
	whole bool
}

// contains 判断偏移是否落在区间内。
func (r byteRange) contains(off uint) bool {
	return off >= r.start && off < r.end
}

// protectSet 汇总"禁止改动"的字节区间。
//
// keyword 区间内的 token 不做大小写改写；indent 区间内的行不做缩进改写。
type protectSet struct {
	keyword []byteRange
	indent  []byteRange
}

// addWhole 加入"整条语句不许动"（关键字 + 缩进，含语句起始行）。
//
// 用于 SQL 语句：需求（2026-12-18）要求"识别为 SQL 语句的部分不进行
// 任何格式化"——整条语句（含首行缩进与体部对齐）原样保留，
// 一个字节都不改。
func (p *protectSet) addWhole(start, end uint) {
	r := byteRange{start: start, end: end, whole: true}
	p.keyword = append(p.keyword, r)
	p.indent = append(p.indent, r)
}

// addInner 加入"只保护节点内部跨行部分"（字符串 / SQL 体）。
//
// 节点的起始行不冻结——那一行属于所在语句，缩进照常算。
func (p *protectSet) addInner(start, end uint) {
	r := byteRange{start: start, end: end}
	p.keyword = append(p.keyword, r)
	p.indent = append(p.indent, r)
}

// addKeywordOnly 只加入关键字集合（缩进仍照常算）。
func (p *protectSet) addKeywordOnly(start, end uint) {
	p.keyword = append(p.keyword, byteRange{start: start, end: end})
}

// keywordHit 报告区间 [start,end) 是否整体落在某个受保护区间内。
func (p *protectSet) keywordHit(start, end uint) bool {
	for _, r := range p.keyword {
		if start >= r.start && end <= r.end {
			return true
		}
	}
	return false
}

// indentProtected 报告该行的行首是否落在受保护区间内。
//
// 判定：
//   - whole 区间：行首落在区间内即保护（含语句起始行）；
//   - inner 区间：还要区间起始行早于本行才保护——区间起始行本身
//     （如 `LET l_a = "123` 那一行）仍按常规缩进。
func (p *protectSet) indentProtected(off uint, line int, lineStarts []uint) bool {
	for _, r := range p.indent {
		if !r.contains(off) {
			continue
		}
		if r.whole {
			return true
		}
		if lineOfByte(lineStarts, r.start) < line {
			return true
		}
	}
	return false
}

// collectProtections 遍历语法树，收集受保护区间。
//
// 规则（自外向内）：
//   - 命中 sqlStatementNodes → 整条语句受保护（关键字 + 缩进都不动）；
//   - 命中 protectedNodes（字符串 / SQL 体）→ 只保护节点内部跨行部分；
//   - 否则继续下探。
//
// 两个特例：
//   - `schema` 节点同时表示顶层声明（`SCHEMA ds`）与 SQL 语句
//     （`DATABASE ds` / `CONNECT TO ds`）。前者是声明，按常规处理；
//   - `foreach`（SQL 游标 FOREACH）体内是 BDL 语句，故只保护头尾的
//     SQL 关键字，体内语句照常格式化。
func collectProtections(root *ts.Node, src []byte) *protectSet {
	p := &protectSet{}
	var walk func(n *ts.Node)
	walk = func(n *ts.Node) {
		if n == nil {
			return
		}
		kind := n.Kind()
		switch {
		case kind == sqlForeachNode:
			protectForeach(p, n, src)
			for i := uint(0); i < n.ChildCount(); i++ {
				walk(n.Child(i))
			}
			return
		case kind == "schema" && isSchemaDeclaration(n, src):
			// 顶层 `SCHEMA ds` 是声明而非 SQL 语句：不保护。
			for i := uint(0); i < n.ChildCount(); i++ {
				walk(n.Child(i))
			}
			return
		case sqlStatementNodes[kind]:
			p.addWhole(n.StartByte(), n.EndByte())
			return
		case protectedNodes[kind]:
			p.addInner(n.StartByte(), n.EndByte())
			return
		}
		for i := uint(0); i < n.ChildCount(); i++ {
			walk(n.Child(i))
		}
	}
	walk(root)
	return p
}

// isSchemaDeclaration 判断 schema 节点是否为顶层声明 `SCHEMA <name>`。
//
// schema 规则同时覆盖 SQL 侧的 DATABASE / CONNECT TO / DISCONNECT /
// SET CONNECTION；只有以 SCHEMA 开头的是顶层声明。
func isSchemaDeclaration(n *ts.Node, src []byte) bool {
	first := n.Child(0)
	if first == nil || first.IsNamed() {
		return false
	}
	return strings.EqualFold(string(src[first.StartByte():first.EndByte()]), "SCHEMA")
}

// protectForeach 保护 SQL 游标 FOREACH 的头尾关键字。
//
// `FOREACH c1 ... END FOREACH` 体内是 BDL 语句，那部分要照常规范化
// （关键字大小写 + 缩进），故只保护 SQL 侧的两个关键字：行首的 FOREACH
// 与行尾的 END FOREACH。
func protectForeach(p *protectSet, n *ts.Node, src []byte) {
	count := n.ChildCount()
	if count == 0 {
		return
	}
	// 头部：FOREACH
	p.addKeywordOnly(n.Child(0).StartByte(), n.Child(0).EndByte())
	// 尾部：END FOREACH
	if count >= 3 {
		end := n.Child(count - 2)
		kw := n.Child(count - 1)
		p.addKeywordOnly(end.StartByte(), kw.EndByte())
	}
	// 头部后续的 SQL 关键字（INTO / USING / WITH REOPTIMIZATION）：
	// 它们也是 SQL 侧的一部分，不改大小写。跳过命名子节点（游标名、
	// 变量等），只取匿名的关键字 token。
	for i := uint(1); i+2 < count; i++ {
		child := n.Child(i)
		if child.IsNamed() {
			continue
		}
		switch strings.ToUpper(string(src[child.StartByte():child.EndByte()])) {
		case "INTO", "USING", "WITH", "REOPTIMIZATION":
			p.addKeywordOnly(child.StartByte(), child.EndByte())
		}
	}
}

// Format 格式化 4GL 源码，返回新文本。
//
// ok=false 表示拒绝格式化（语法树有 ERROR），返回原文。
// 幂等：对已格式化的文本再次调用结果不变。
func Format(tree *ts.Tree, src []byte, opts Options) (string, bool) {
	if tree == nil {
		return string(src), false
	}
	root := tree.RootNode()
	if root == nil || root.HasError() {
		return string(src), false
	}

	prot := collectProtections(root, src)

	edits := keywordEdits(root, src, opts.KeywordCase, prot)
	edits = append(edits, indentEdits(root, src, opts.IndentUnit, prot)...)
	if len(edits) == 0 {
		return string(src), true
	}

	sort.Slice(edits, func(i, j int) bool {
		if edits[i].start != edits[j].start {
			return edits[i].start < edits[j].start
		}
		return edits[i].end < edits[j].end
	})
	return apply(src, edits), true
}

// edit 是一处文本替换（字节区间，含头不含尾）。
type edit struct {
	start, end uint
	text       string
}

// apply 按序应用编辑（互不重叠）。
func apply(src []byte, edits []edit) string {
	var out bytes.Buffer
	out.Grow(len(src))
	var pos uint
	for _, e := range edits {
		if e.start < pos {
			continue // 防御：重叠编辑跳过（理论上不会出现）
		}
		out.Write(src[pos:e.start])
		out.WriteString(e.text)
		pos = e.end
	}
	out.Write(src[pos:])
	return out.String()
}

// ---------------------------------------------------------------------------
// 关键字大小写
// ---------------------------------------------------------------------------

// keywordEdits 收集关键字大小写改写。
//
// 只改写**匿名 token**（node.IsNamed()==false）：tree-sitter 里关键字与
// 标点是匿名 token，而标识符/字符串/注释/数字都是命名节点——所以这条
// 规则天然不会碰用户标识符与字面量内容。匿名 token 里含字母的即是
// 关键字（TRUE/FALSE 这类字面量关键字在 BDL grammar 里是命名节点
// boolean，同样不会被动）。
//
// 受保护区间（SQL 语句、字符串）内的 token 一律跳过——需求
// （2026-12-18）：SQL 部分完全不动。
func keywordEdits(root *ts.Node, src []byte, keywordCase string, prot *protectSet) []edit {
	if keywordCase != "upper" && keywordCase != "lower" {
		return nil
	}

	var edits []edit
	var visit func(n *ts.Node)
	visit = func(n *ts.Node) {
		if n == nil {
			return
		}
		if !n.IsNamed() {
			text := src[n.StartByte():n.EndByte()]
			// 预处理指令（&include/&define…）大小写敏感：grammar 的
			// external scanner 只认小写——实测 &include 大写后解析
			// 直接报 4 个 ERROR（语料 aapi002.4gl 踩过）。绝不动它们。
			if len(text) > 0 && text[0] == '&' {
				return
			}
			// 受保护区间（SQL 语句体等）内不动大小写
			if prot.keywordHit(n.StartByte(), n.EndByte()) {
				return
			}
			if hasLetter(text) {
				var want string
				if keywordCase == "upper" {
					want = strings.ToUpper(string(text))
				} else {
					want = strings.ToLower(string(text))
				}
				if want != string(text) {
					edits = append(edits, edit{start: n.StartByte(), end: n.EndByte(), text: want})
				}
			}
			return // 匿名 token 是叶子
		}
		// 遍历全部子节点（含匿名；NamedChildren 只给命名的）
		count := n.ChildCount()
		for i := uint(0); i < count; i++ {
			visit(n.Child(i))
		}
	}
	visit(root)
	return edits
}

// hasLetter 报告字节里是否含 ASCII 字母（用于区分关键字与纯标点）。
func hasLetter(b []byte) bool {
	for _, c := range b {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 缩进
// ---------------------------------------------------------------------------

// indentEdits 收集行首缩进改写。
//
// 每行的缩进 = 该行首 token 的"块祖先链"深度（祖先起始行严格早于本行
// 的 blockNodes 计数）；行首 token 是回退关键字（END/ELSE/CATCH）时
// 再减一。空行不改；多行块注释内部的行不改（防止改坏注释排版）。
//
// 另外：
//   - **续行**（CALL/RUN 语句跨行时）额外缩进一级（continuationNodes）；
//   - **受保护区域**（跨行字符串、SQL 语句体）内的行原样保留。
func indentEdits(root *ts.Node, src []byte, indentUnit string, prot *protectSet) []edit {
	if indentUnit == "" {
		return nil
	}

	lineStarts := lineStartOffsets(src)
	var edits []edit

	for li := 0; li < len(lineStarts); li++ {
		line := li
		var lineEnd uint
		if li+1 < len(lineStarts) {
			lineEnd = lineStarts[li+1]
		} else {
			lineEnd = uint(len(src))
		}
		// 本行内容范围（不含换行符）
		contentEnd := lineEnd
		if contentEnd > 0 && src[contentEnd-1] == '\n' {
			contentEnd--
		}
		if contentEnd > 0 && src[contentEnd-1] == '\r' {
			contentEnd--
		}

		// 行首第一个非空白字符
		off := lineStarts[li]
		for off < contentEnd && (src[off] == ' ' || src[off] == '\t') {
			off++
		}
		if off >= contentEnd {
			continue // 空行（或只有空白）：不动
		}

		// 受保护区域（跨行字符串续行、SQL 语句体）：整行原样保留。
		//
		// 判据是"区间起始行早于本行"——区间自己的第一行仍按常规缩进
		// （如 SQL 语句首行要随所在块对齐），只有跨行延续下来的行保持原样。
		if prot.indentProtected(off, line, lineStarts) {
			continue
		}

		// 多行块注释内部：行首落在 comment 节点里且该注释起始行更早
		node := root.DescendantForByteRange(off, off)
		if node == nil {
			continue
		}
		if node.Kind() == "comment" && lineOfByte(lineStarts, node.StartByte()) < line {
			continue
		}

		// 块深度：祖先链上 startLine < 本行 的 blockNodes 计数。
		//
		// 同一行可以同时开启多个块（如 `DEFINE l_rec RECORD`：define 与
		// record 两个块都起于本行）。此时它们对本行的缩进贡献只有一级，
		// 否则记录体每行会多缩进一级。故按 startLine 去重：每个起始行
		// 最多贡献一级。
		depth := 0
		lastStartLine := -1
		for a := node; a != nil; a = a.Parent() {
			startLine := lineOfByte(lineStarts, a.StartByte())
			if !blockNodes[a.Kind()] || startLine >= line {
				continue
			}
			if startLine == lastStartLine {
				continue // 同一行已计入一级
			}
			depth++
			lastStartLine = startLine
		}

		// 续行深度：CALL/RUN 语句跨行时，参数行与 RETURNING 行都相对
		// 语句首行再缩进一级。
		//
		// 祖先链上的 call/run 节点起始行早于本行 → 本行是它的续行。
		// 参数（expression）与 RETURNING（returning）都是 call/run 的
		// 后代，故自动一并覆盖。同一起始行只计一级（嵌套调用不叠加）。
		contDepth := 0
		lastContLine := -1
		for a := node; a != nil; a = a.Parent() {
			startLine := lineOfByte(lineStarts, a.StartByte())
			if !continuationNodes[a.Kind()] || startLine >= line {
				continue
			}
			if startLine == lastContLine {
				continue
			}
			contDepth++
			lastContLine = startLine
		}
		depth += contDepth

		// 回退关键字（行首 token 是匿名 END/ELSE/CATCH）
		if !node.IsNamed() {
			if closerKeywords[strings.ToUpper(string(src[node.StartByte():node.EndByte()]))] {
				depth--
			}
		}

		if depth < 0 {
			depth = 0
		}
		want := strings.Repeat(indentUnit, depth)
		cur := string(src[lineStarts[li]:off])
		if cur != want {
			edits = append(edits, edit{start: lineStarts[li], end: off, text: want})
		}
	}
	return edits
}

// lineStartOffsets 返回每行起始字节偏移（首行为 0）。
func lineStartOffsets(src []byte) []uint {
	starts := make([]uint, 0, 64)
	starts = append(starts, 0)
	for i, c := range src {
		if c == '\n' {
			starts = append(starts, uint(i+1))
		}
	}
	return starts
}

// lineOfByte 用二分查找返回字节偏移所在的行号（0 基）。
func lineOfByte(starts []uint, off uint) int {
	lo, hi := 0, len(starts)
	for lo < hi {
		mid := (lo + hi) / 2
		if starts[mid] <= off {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo - 1
}
