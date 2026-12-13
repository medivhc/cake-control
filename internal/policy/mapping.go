package policy

import (
	"fmt"
	"math/bits"
	"strconv"
	"strings"
)

// classTins maps the user-facing class to the logical tin for each tin mode.
// See docs/DESIGN.md §4.2.
var classTins = map[string]map[Class]int{
	"besteffort": {ClassBestEffort: 0},
	"diffserv3":  {ClassBulk: 1, ClassBestEffort: 0, ClassVoice: 2},
	"diffserv4":  {ClassBulk: 1, ClassBestEffort: 0, ClassVideo: 2, ClassVoice: 3},
	"diffserv8":  {ClassBulk: 1, ClassBestEffort: 2, ClassVideo: 3, ClassVoice: 6},
	"precedence": {ClassBestEffort: 0},
}

func tinCountForMode(mode string) int {
	switch mode {
	case "besteffort":
		return 1
	case "diffserv3":
		return 3
	case "diffserv4":
		return 4
	case "diffserv8", "precedence":
		return 8
	default:
		return 0
	}
}

func defaultTinOrder(mode string) []uint8 {
	switch mode {
	case "besteffort":
		return []uint8{0}
	case "diffserv3":
		return []uint8{1, 0, 2}
	case "diffserv4":
		return []uint8{1, 0, 2, 3}
	case "diffserv8", "precedence":
		return []uint8{0, 1, 2, 3, 4, 5, 6, 7}
	default:
		return nil
	}
}

func validTinOrder(order []uint8, n int) bool {
	if n <= 0 || len(order) != n {
		return false
	}
	seen := make([]bool, n)
	for _, tin := range order {
		if int(tin) >= n || seen[tin] {
			return false
		}
		seen[tin] = true
	}
	return true
}

// resolveTinOrder prefers the data-plane-provided ABI. A missing or mismatched
// order is defaulted per DESIGN table; callers surface that as a diagnostic.
func resolveTinOrder(mode string, caps Capabilities) (order []uint8, source string) {
	n := tinCountForMode(mode)
	if n == 0 {
		return nil, "unsupported"
	}
	if caps.Tins == n && validTinOrder(caps.TinOrder, n) {
		return caps.TinOrder, "caps"
	}
	if caps.Tins == 0 {
		return defaultTinOrder(mode), "default_unknown"
	}
	return defaultTinOrder(mode), "default_mismatch"
}

func tinToFwMark(tin int, order []uint8) (uint32, error) {
	for i, got := range order {
		if int(got) == tin {
			return uint32(i + 1), nil
		}
	}
	return 0, fmt.Errorf("tin %d is not in tin_order", tin)
}

func classToFwMark(class Class, mode string, order []uint8) (uint32, error) {
	tins, ok := classTins[mode]
	if !ok {
		return 0, fmt.Errorf("unsupported tin_mode %q", mode)
	}
	tin, ok := tins[class]
	if !ok {
		return 0, fmt.Errorf("class %q is unsupported in tin_mode %q", class, mode)
	}
	return tinToFwMark(tin, order)
}

// parseRawFwMark parses <raw:N>; N is a fwmark in [1,tinCount].
func parseRawFwMark(class string, mode string) (uint32, bool, error) {
	if !strings.HasPrefix(class, "<raw:") || !strings.HasSuffix(class, ">") {
		return 0, false, nil
	}
	raw := strings.TrimSuffix(strings.TrimPrefix(class, "<raw:"), ">")
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, true, fmt.Errorf("invalid raw fwmark %q", class)
	}
	if mode != "diffserv8" && mode != "precedence" {
		return 0, true, fmt.Errorf("raw fwmark is only supported in diffserv8/precedence, not %q", mode)
	}
	if n > tinCountForMode(mode) {
		return 0, true, fmt.Errorf("raw fwmark %d exceeds tin count %d", n, tinCountForMode(mode))
	}
	return uint32(n), true, nil
}

// matchSpecificity implements the deterministic integer in DESIGN §4.4.
func matchSpecificity(m Match) int {
	spec := 0
	if len(m.Apps) > 0 {
		spec += 1000 + len(m.Apps)
	}
	if len(m.Domains) > 0 {
		maxLabels, maxLen := 0, 0
		for _, d := range m.Domains {
			labels := 1
			for _, r := range d {
				if r == '.' {
					labels++
				}
			}
			if labels > maxLabels {
				maxLabels = labels
			}
			if len(d) > maxLen {
				maxLen = len(d)
			}
		}
		spec += 100*maxLabels + maxLen/256
	}
	if len(m.CIDRs) > 0 {
		maxPrefix := 0
		for _, c := range m.CIDRs {
			if i := strings.LastIndexByte(c, '/'); i >= 0 {
				if n, err := strconv.Atoi(c[i+1:]); err == nil && n > maxPrefix {
					maxPrefix = n
				}
			}
		}
		spec += 100 + maxPrefix
	}
	if len(m.Ports) > 0 {
		best := 0
		for _, p := range m.Ports {
			size := int(p.To) - int(p.From) + 1
			if size < 1 {
				continue
			}
			width := bits.Len(uint(size - 1))
			score := 50 + (16 - width)
			if score > best {
				best = score
			}
		}
		spec += best
	}
	if len(m.DSCP) > 0 {
		spec += 10
	}
	if len(m.Protocols) > 0 {
		spec += 5
	}
	if m.Direction != "" {
		spec += 5
	}
	if m.Link != "" {
		spec += 5
	}
	return spec
}
