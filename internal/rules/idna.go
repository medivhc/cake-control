package rules

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// NormalizeDomain 把域名规范化为与 DNS 比较一致的小写 ASCII/IDNA 形式。
// 见 docs/DESIGN.md §8.3：小写、IDNA ASCII、去掉末尾点，只做后缀匹配。
//
// 规则：
//   - 去掉首尾空白与末尾的根点（.）；
//   - 全角句点/表意句点映射为 ASCII '.' 并转小写；
//   - 每个标签按 UTS#46 的常见子集做映射；非 ASCII 标签用 RFC 3492
//     punycode 编码并加 "xn--" 前缀；
//   - 标签 1..63 字节、总长 <=253 字节，禁止空标签、首尾 '-' 与
//     非字母数字/连字符字符。
//
// 实现保持零外部依赖（不引入 x/net/idna）；它覆盖 NFC 后的常见 Unicode
// 标签，但不做完整 UTS#46 的 mapping/validation 表。
func NormalizeDomain(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("domain is empty")
	}
	// 常见全角/表意句点按 DNS 展示形式折叠；末尾根点去除。
	s = strings.Map(func(r rune) rune {
		switch r {
		case '\u3002', '\uff0e', '\uff61':
			return '.'
		default:
			return r
		}
	}, s)
	if strings.HasSuffix(s, ".") {
		s = s[:len(s)-1]
	}
	if s == "" {
		return "", fmt.Errorf("domain is empty")
	}
	if strings.ContainsAny(s, "*/ \t\r\n") {
		return "", fmt.Errorf("domain %q contains a forbidden character", s)
	}
	labels := strings.Split(s, ".")
	out := make([]string, len(labels))
	total := 0
	for i, raw := range labels {
		if raw == "" {
			return "", fmt.Errorf("domain %q has an empty label", s)
		}
		label := strings.ToLower(raw)
		if !utf8.ValidString(label) {
			return "", fmt.Errorf("domain %q is not valid UTF-8", s)
		}
		var enc string
		if isASCII(label) {
			if err := validateASCIILabel(label); err != nil {
				return "", fmt.Errorf("domain %q: %w", s, err)
			}
			enc = label
		} else {
			if err := validateUnicodeLabel(label); err != nil {
				return "", fmt.Errorf("domain %q: %w", s, err)
			}
			var err error
			enc, err = punyEncodeLabel(label)
			if err != nil {
				return "", fmt.Errorf("domain %q: %w", s, err)
			}
			if len(enc) > 63 {
				return "", fmt.Errorf("domain %q has a label longer than 63 bytes", s)
			}
			if err := validateASCIILabel(enc); err != nil {
				return "", fmt.Errorf("domain %q: %w", s, err)
			}
		}
		if len(enc) == 0 || len(enc) > 63 {
			return "", fmt.Errorf("domain %q has a label outside 1..63 bytes", s)
		}
		total += len(enc)
		if i > 0 {
			total++ // dot
		}
		if total > 253 {
			return "", fmt.Errorf("domain %q is longer than 253 bytes", s)
		}
		out[i] = enc
	}
	return strings.Join(out, "."), nil
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func validateASCIILabel(label string) error {
	if label == "" {
		return fmt.Errorf("empty label")
	}
	if len(label) > 63 {
		return fmt.Errorf("label %q is longer than 63 bytes", label)
	}
	if label[0] == '-' || label[len(label)-1] == '-' {
		return fmt.Errorf("label %q begins or ends with '-'", label)
	}
	for i := 0; i < len(label); i++ {
		c := label[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			continue
		}
		return fmt.Errorf("label %q has an invalid character %q", label, c)
	}
	return nil
}

func validateUnicodeLabel(label string) error {
	if label == "" {
		return fmt.Errorf("empty label")
	}
	if strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
		return fmt.Errorf("label %q begins or ends with '-'", label)
	}
	for _, r := range label {
		if unicode.IsControl(r) || unicode.IsSpace(r) || r == 0 {
			return fmt.Errorf("label %q contains whitespace/control characters", label)
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || r == '-' {
			continue
		}
		return fmt.Errorf("label %q has an invalid character %q", label, r)
	}
	return nil
}

// punyEncodeLabel 实现 RFC 3492 punycode 编码（不含 "xn--" 前缀）。
func punyEncodeLabel(label string) (string, error) {
	if isASCII(label) {
		return label, nil
	}
	const (
		base        = 36
		tMin        = 1
		tMax        = 26
		skew        = 38
		damp        = 700
		initialBias = 72
		initialN    = 128
		maxInt      = int(^uint(0) >> 1)
	)
	input := []rune(label)
	var out []byte
	basic := 0
	for _, r := range input {
		if r < 0x80 {
			out = append(out, byte(r))
			basic++
		}
	}
	if basic > 0 && basic < len(input) {
		out = append(out, '-')
	}
	n, delta, bias := initialN, 0, initialBias
	h := basic
	for h < len(input) {
		m := maxInt
		for _, r := range input {
			if int(r) >= n && int(r) < m {
				m = int(r)
			}
		}
		if m == maxInt {
			return "", fmt.Errorf("punycode: no code point")
		}
		if m-n > (maxInt-delta)/(h+1) {
			return "", fmt.Errorf("punycode: overflow")
		}
		delta += (m - n) * (h + 1)
		n = m
		for _, r := range input {
			if int(r) < n {
				delta++
				if delta == maxInt {
					return "", fmt.Errorf("punycode: overflow")
				}
			}
			if int(r) != n {
				continue
			}
			q := delta
			for k := base; ; k += base {
				t := k - bias
				switch {
				case t < tMin:
					t = tMin
				case t > tMax:
					t = tMax
				}
				if q < t {
					break
				}
				out = append(out, punyDigit(t+(q-t)%(base-t)))
				q = (q - t) / (base - t)
			}
			out = append(out, punyDigit(q))
			bias = punyAdapt(delta, h+1, h == basic, base, tMin, tMax, skew, damp)
			delta = 0
			h++
		}
		delta++
		n++
	}
	return "xn--" + string(out), nil
}

func punyAdapt(delta, numPoints int, firstTime bool, base, tMin, tMax, skew, damp int) int {
	if firstTime {
		delta /= damp
	} else {
		delta /= 2
	}
	delta += delta / numPoints
	k := 0
	for delta > ((base-tMin)*tMax)/2 {
		delta /= base - tMin
		k += base
	}
	return k + (base-tMin+1)*delta/(delta+skew)
}

func punyDigit(d int) byte {
	switch {
	case d < 26:
		return byte('a' + d)
	default:
		return byte('0' + d - 26)
	}
}

// DomainSuffixMatch reports whether pattern is a DNS suffix of name
// (exact match or a subdomain boundary), e.g. example.com matches
// a.example.com but not notexample.com. Inputs are normalized first.
func DomainSuffixMatch(pattern, name string) bool {
	p, err := NormalizeDomain(pattern)
	if err != nil {
		return false
	}
	n, err := NormalizeDomain(name)
	if err != nil {
		return false
	}
	return p == n || strings.HasSuffix(n, "."+p)
}
