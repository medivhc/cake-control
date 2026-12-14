package rules

// suffixTrie 保存 domain 后缀（example.com 命中 a.example.com）。
// TODO(W-13): 实现 IDNA 规范化、后缀查找与数量上限。
type suffixTrie struct{}

// cidrTrie 保存 canonical CIDR，按最长前缀匹配。
// TODO(W-13): 实现 netip.Prefix trie 与 IPv4/IPv6 双栈。
type cidrTrie struct{}
