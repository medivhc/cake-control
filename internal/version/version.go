// Package version 保存构建版本；发布时用 -ldflags 覆盖。
package version

var (
	// Version 是语义化版本。
	Version = "0.1.0-dev"
	// Commit 是构建提交。
	Commit = "unknown"
)
