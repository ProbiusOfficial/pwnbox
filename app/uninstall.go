package main

// UninstallPlan 是卸载面板的数据：要删哪两个目录、数据目录是从哪来的。
type UninstallPlan struct {
	InstallDir string `json:"installDir"`
	DataDir    string `json:"dataDir"`
	Source     string `json:"source"`
	Verified   bool   `json:"verified"`
	// Trusted 表示「这个路径可以删」：要么有归属标记，要么就是注册表里那条我们自己写的记录。
	// 面板据此决定显示 ✓ 还是 ⚠（Verified 只反映标记文件）。
	Trusted bool `json:"trusted"`
	// Portable 为 true 表示没有注册表记录（便携运行或从未安装过），
	// 数据目录只能由用户指定。
	Portable bool `json:"portable"`
	// DataInsideInstall 提醒「数据目录在安装目录里面」——
	// 这种情况下「只删程序、保留数据」其实保不住数据。
	DataInsideInstall bool `json:"dataInsideInstall"`
}
