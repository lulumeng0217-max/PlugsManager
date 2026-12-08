package browser

import "strings"

// svgStepNames 是 XPath 1.0 里“没有命名空间就匹配不到”的 SVG 元素名。
//
// HTML 文档里的 <svg> 及内部节点属于 http://www.w3.org/2000/svg 命名空间，
// 而 XPath 1.0 的无前缀 name test 只匹配“没有命名空间”的元素。所以
// `/html/.../i[1]/svg[1]`、`/.../path[1]` 这类选择器在 Chrome 的
// document.evaluate 和 Playwright 的 xpath 引擎里都永远找不到节点。
//
// 典型现场：Element UI 的树展开箭头是 <i class="el-tree-node__expand-icon"><svg/></i>，
// observe 返回的正是 i/svg 路径；点 svg 失败，点它的 HTML 包装 <i> 才能展开。
var svgStepNames = map[string]struct{}{
	"svg": {}, "g": {}, "path": {}, "circle": {}, "ellipse": {},
	"line": {}, "polyline": {}, "polygon": {}, "rect": {},
	"text": {}, "tspan": {}, "textpath": {}, "defs": {}, "use": {},
	"clippath": {}, "lineargradient": {}, "radialgradient": {}, "stop": {},
	"mask": {}, "pattern": {}, "symbol": {}, "marker": {}, "image": {},
}

// NormalizeSelector 修复“最后一步指向 SVG 子节点”的选择器，改为点它的 HTML 包装元素。
//
// 输入可以是 `xpath=...`、裸 `/html/...` 或普通 CSS 选择器；只有 xpath 会被改写。
// 改写是幂等的，可以重复调用。
func NormalizeSelector(selector string) string {
	s := strings.TrimSpace(selector)
	if s == "" {
		return s
	}

	prefix := ""
	path := s
	if strings.HasPrefix(strings.ToLower(s), "xpath=") {
		prefix = s[:len("xpath=")]
		path = s[len("xpath="):]
	} else if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "(") {
		// 裸 xpath：/html/... 或 (//div)[1]。
		prefix = "xpath="
	}

	trimmed := true
	for trimmed {
		path, trimmed = trimTrailingSVGStep(path)
	}
	if path == "" {
		return s
	}
	return prefix + path
}

// trimTrailingSVGStep 去掉结尾的 /svg[1]、/path[2] 这类 SVG 步骤。
func trimTrailingSVGStep(path string) (string, bool) {
	idx := strings.LastIndexByte(path, '/')
	if idx < 0 || idx == len(path)-1 {
		return path, false
	}
	step := path[idx+1:]
	name := step
	if bracket := strings.IndexByte(name, '['); bracket >= 0 {
		name = name[:bracket]
	}
	if _, ok := svgStepNames[strings.ToLower(name)]; !ok {
		return path, false
	}
	// 保留一个非空父路径，避免把 "svg" 本身改没。
	parent := path[:idx]
	if parent == "" {
		return path, false
	}
	return parent, true
}
