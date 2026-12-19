# Windows 构建/冒烟入口。
# 控制面 Service 与 named pipe ACL 已实现（见 docs/PLATFORMS.md），
# 但服务安装/管道运行期冒烟需要管理员权限与真实 Windows runner；
# 本脚本只执行主机可见的构建检查，不伪造服务安装成功。
$ErrorActionPreference = "Stop"
Set-Location (Join-Path $PSScriptRoot "..")

go build ./...
Write-Output "windows-smoke: go build ./... 通过；Service 安装与 named pipe ACL 运行期验证需管理员在 Windows runner 执行（见 docs/PLATFORMS.md）"
