//go:build android

package platform

import "path/filepath"

func defaultPaths() Paths {
	// Android 上真实路径由 VpnService 通过 mobile.Start 注入；
	// 这里只提供可编译的进程内默认值。
	base := filepath.Join("files", "cake-control")
	return Paths{
		ConfigFile: "",
		DBPath:     filepath.Join(base, "state.db"),
		Socket:     "",
		LogDir:     "",
	}
}

func platformFeatures() []string { return []string{"vpnservice", "gomobile", "uid-owner"} }
