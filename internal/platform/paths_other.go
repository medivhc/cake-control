//go:build !linux && !windows && !android

package platform

func defaultPaths() Paths {
	return Paths{
		ConfigFile: "cake-control.yaml",
		DBPath:     "state.db",
		Socket:     "cake-control.sock",
		LogDir:     "logs",
	}
}

func platformFeatures() []string { return []string{"unsupported"} }
