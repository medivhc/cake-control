//go:build linux && !android

package platform

import (
	"bufio"
	"os"
	"strconv"
	"strings"
)

func admin() bool {
	if os.Geteuid() == 0 {
		return true
	}
	// CAP_NET_ADMIN 是 capability 位 12；systemd unit 可通过 AmbientCapabilities
	// 授予非 root 进程。解析 /proc/self/status 避免引入 cgo/libcap。
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "CapEff:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return false
		}
		v, err := strconv.ParseUint(fields[1], 16, 64)
		if err != nil {
			return false
		}
		return v&(1<<12) != 0
	}
	return false
}
