//go:build linux && !android

package platform

// linuxPathRoot 便于测试覆盖；生产由 systemd unit 固定。
var linuxPathRoot = "/"

func defaultPaths() Paths {
	root := linuxPathRoot
	return Paths{
		ConfigFile: root + "etc/cake-control/config.yaml",
		DBPath:     root + "var/lib/cake-control/state.db",
		Socket:     root + "run/cake-control/control.sock",
		LogDir:     root + "var/log/cake-control",
	}
}

func platformFeatures() []string {
	return []string{"systemd-notify", "unix-socket", "so-peercred", "sighup-reload"}
}
