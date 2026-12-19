//go:build windows

package platform

import (
	"os"
	"path/filepath"
)

func defaultPaths() Paths {
	root := os.Getenv("ProgramData")
	if root == "" {
		root = `C:\ProgramData`
	}
	base := filepath.Join(root, "cake-control")
	return Paths{
		ConfigFile: filepath.Join(base, "config.yaml"),
		DBPath:     filepath.Join(base, "state.db"),
		Socket:     `\\.\pipe\cake-control`,
		LogDir:     filepath.Join(base, "logs"),
	}
}

func platformFeatures() []string { return []string{"windows-service", "named-pipe", "pipe-acl"} }
