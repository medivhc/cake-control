package rules

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"
)

// suffixTrie 保存 domain 后缀（example.com 命中 example.com 与
// a.example.com，不命中 notexample.com）。标签按从右到左（TLD→主机）组织。
// 见 docs/DESIGN.md §8.3、§8.4。
type suffixTrie struct {
	root  *suffixNode
	count int
}

type suffixNode struct {
	children map[string]*suffixNode
	values   []int
}

func newSuffixTrie() *suffixTrie { return &suffixTrie{root: &suffixNode{}} }

// insert 把规范化后的域名后缀关联到 value（通常是规则索引）。
// 同一域名重复插入同一 value 是幂等的。
func (t *suffixTrie) insert(domain string, value int) error {
	norm, err := NormalizeDomain(domain)
	if err != nil {
		return err
	}
	if t.root == nil {
		t.root = &suffixNode{}
	}
	labels := strings.Split(norm, ".")
	n := t.root
	for i := len(labels) - 1; i >= 0; i-- {
		label := labels[i]
		if n.children == nil {
			n.children = make(map[string]*suffixNode, 1)
		}
		next := n.children[label]
		if next == nil {
			next = &suffixNode{}
			n.children[label] = next
		}
		n = next
	}
	for _, v := range n.values {
		if v == value {
			return nil
		}
	}
	n.values = append(n.values, value)
	t.count++
	return nil
}

// match 返回所有后缀命中的 value。遍历按后缀长度递增（先短后缀），
// 调用方如需确定性顺序会自行排序。
func (t *suffixTrie) match(qname string) []int {
	if t == nil || t.root == nil {
		return nil
	}
	norm, err := NormalizeDomain(qname)
	if err != nil {
		return nil
	}
	labels := strings.Split(norm, ".")
	n := t.root
	var out []int
	for i := len(labels) - 1; i >= 0; i-- {
		next := n.children[labels[i]]
		if next == nil {
			break
		}
		n = next
		if len(n.values) > 0 {
			out = append(out, n.values...)
		}
	}
	return out
}

// contains reports whether any stored suffix matches qname.
func (t *suffixTrie) contains(qname string) bool {
	return len(t.match(qname)) > 0
}

func (t *suffixTrie) size() int {
	if t == nil {
		return 0
	}
	return t.count
}

// cidrTrie 保存 canonical CIDR，按最长前缀匹配，IPv4/IPv6 独立根。
// 见 docs/DESIGN.md §8.3、§8.4。
type cidrTrie struct {
	roots [2]*cidrNode // 0 = IPv4, 1 = IPv6
	count int
}

type cidrNode struct {
	children [2]*cidrNode
	values   []int
}

func newCIDRTrie() *cidrTrie { return &cidrTrie{} }

func cidrFamily(addr netip.Addr) int {
	if addr.Is4() {
		return 0
	}
	return 1
}

// insertPrefix 把 canonical 前缀关联到 value。非 canonical 前缀会被掩码。
func (t *cidrTrie) insertPrefix(p netip.Prefix, value int) error {
	if !p.IsValid() {
		return fmt.Errorf("invalid prefix")
	}
	p = p.Masked()
	addr := p.Addr()
	if addr.Is4In6() {
		addr = addr.Unmap()
		p = netip.PrefixFrom(addr, p.Bits()-96)
		if p.Bits() < 0 {
			return fmt.Errorf("invalid IPv4-mapped prefix length")
		}
	}
	fam := cidrFamily(addr)
	bits := p.Bits()
	var bytes [16]byte
	a16 := addr.As16()
	if fam == 0 {
		a4 := addr.As4()
		bytes = [16]byte{a4[0], a4[1], a4[2], a4[3]}
	} else {
		bytes = a16
	}
	if t.roots[fam] == nil {
		t.roots[fam] = &cidrNode{}
	}
	n := t.roots[fam]
	for i := 0; i < bits; i++ {
		b := (bytes[i/8] >> (7 - uint(i%8))) & 1
		if n.children[b] == nil {
			n.children[b] = &cidrNode{}
		}
		n = n.children[b]
	}
	for _, v := range n.values {
		if v == value {
			return nil
		}
	}
	n.values = append(n.values, value)
	t.count++
	return nil
}

// insert 解析并插入字符串 CIDR。
func (t *cidrTrie) insert(cidr string, value int) error {
	p, err := netip.ParsePrefix(cidr)
	if err != nil {
		return err
	}
	return t.insertPrefix(p, value)
}

// lookup 返回 addr 命中的 value，最长前缀优先。
func (t *cidrTrie) lookup(addr netip.Addr) []int {
	if t == nil || !addr.IsValid() {
		return nil
	}
	if addr.Is4In6() {
		addr = addr.Unmap()
	}
	fam := cidrFamily(addr)
	n := t.roots[fam]
	if n == nil {
		return nil
	}
	bits := 128
	var bytes [16]byte
	if fam == 0 {
		bits = 32
		a4 := addr.As4()
		bytes = [16]byte{a4[0], a4[1], a4[2], a4[3]}
	} else {
		bytes = addr.As16()
	}
	// 记录路径上每个节点的命中；回溯时反向（最长前缀优先）。
	type hit struct {
		depth  int
		values []int
	}
	var hits []hit
	for i := 0; i < bits; i++ {
		b := (bytes[i/8] >> (7 - uint(i%8))) & 1
		n = n.children[b]
		if n == nil {
			break
		}
		if len(n.values) > 0 {
			hits = append(hits, hit{depth: i + 1, values: n.values})
		}
	}
	if len(hits) == 0 {
		return nil
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].depth > hits[j].depth })
	out := make([]int, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.values...)
	}
	return out
}

// contains reports whether addr is covered by any stored prefix.
func (t *cidrTrie) contains(addr netip.Addr) bool {
	return len(t.lookup(addr)) > 0
}

// match 解析字符串地址并查找。
func (t *cidrTrie) match(addr string) []int {
	a, err := netip.ParseAddr(strings.TrimSpace(addr))
	if err != nil {
		return nil
	}
	return t.lookup(a)
}

func (t *cidrTrie) size() int {
	if t == nil {
		return 0
	}
	return t.count
}
