//go:build android

package platform

import "os"

// Android VpnService 普通应用无 CAP_NET_ADMIN；root 进程才视为管理员。
func admin() bool { return os.Geteuid() == 0 }
