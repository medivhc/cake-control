# Windows 服务/named pipe 冒烟入口。W-02 只做构建，W-14 补服务安装。
$ErrorActionPreference = "Stop"
Set-Location (Join-Path $PSScriptRoot "..")

go build ./...
Write-Output "windows-smoke: W-14 尚未实现（service install / named pipe ACL）"
