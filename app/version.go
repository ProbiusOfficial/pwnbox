package main

// appVersion 是构建时注入的版本号（-ldflags "-X main.appVersion=<ver>"）。
// 带 -dev 后缀的版本会被更新检查判定为开发版，因此不要把这里的默认值用于发版。
var appVersion = "0.1.2-dev"

func (a *App) AppVersion() string { return appVersion }
