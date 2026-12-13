package policy

// Validate 一次性收集文档的全部语法/语义诊断。
//
// TODO(W-10): 按 docs/DESIGN.md §4.3 实现 apiVersion、id、速率区间、
// target/interval、枚举、CIDR/IDNA、规则唯一性、动作互斥与资源上限；
// 不因第一个错误提前返回。
func Validate(doc Document, caps Capabilities) []Diagnostic {
	_ = doc
	_ = caps
	return []Diagnostic{{
		Severity: "error",
		Code:     "policy.not_implemented",
		Path:     "/",
		Message:  "W-10: policy.Validate 尚未实现",
	}}
}
