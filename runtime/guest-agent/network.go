package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

var networkNameRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)

type commandSpec struct {
	name        string
	args        []string
	ignoreError bool
}

// NetworkConfigurator 网络配置器（在 Guest VM 内执行）
type NetworkConfigurator struct{}

// NewNetworkConfigurator 创建网络配置器
func NewNetworkConfigurator() *NetworkConfigurator {
	return &NetworkConfigurator{}
}

// runCommands 依次执行命令，任一失败则返回错误
func runCommands(ctx context.Context, commands []commandSpec) error {
	for _, spec := range commands {
		log.Printf("[net] exec: %s %s", spec.name, strings.Join(spec.args, " "))
		cmd := exec.CommandContext(ctx, spec.name, spec.args...)
		output, err := cmd.CombinedOutput()
		if err != nil {
			if spec.ignoreError {
				continue
			}
			return fmt.Errorf("command %q failed: %s: %w", spec.name+" "+strings.Join(spec.args, " "), strings.TrimSpace(string(output)), err)
		}
	}
	return nil
}

func validateNetName(name string) error {
	if !networkNameRE.MatchString(name) {
		return fmt.Errorf("invalid network interface name: %q", name)
	}
	return nil
}

func validateIPv4(ip string) error {
	parsed := net.ParseIP(strings.TrimSpace(ip))
	if parsed == nil || parsed.To4() == nil {
		return fmt.Errorf("invalid IPv4 address: %q", ip)
	}
	return nil
}

func validateCIDR(cidr string) (string, error) {
	ip, network, err := net.ParseCIDR(strings.TrimSpace(cidr))
	if err != nil || ip.To4() == nil || network == nil {
		return "", fmt.Errorf("invalid IPv4 CIDR: %q", cidr)
	}
	ones, bits := network.Mask.Size()
	if bits != 32 {
		return "", fmt.Errorf("invalid IPv4 CIDR: %q", cidr)
	}
	return strconv.Itoa(ones), nil
}

func validatePrefix(prefix string) error {
	n, err := strconv.Atoi(strings.TrimSpace(prefix))
	if err != nil || n < 0 || n > 32 {
		return fmt.Errorf("invalid IPv4 prefix: %q", prefix)
	}
	return nil
}

func validatePort(port string) error {
	n, err := strconv.Atoi(strings.TrimSpace(port))
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("invalid port: %q", port)
	}
	return nil
}

// CreateBridge 创建网桥并配置 NAT
func (n *NetworkConfigurator) CreateBridge(ctx context.Context, name, subnet, gateway string) error {
	if err := validateNetName(name); err != nil {
		return err
	}
	mask, err := validateCIDR(subnet)
	if err != nil {
		return err
	}
	if err := validateIPv4(gateway); err != nil {
		return err
	}

	commands := []commandSpec{
		{name: "ip", args: []string{"link", "add", name, "type", "bridge"}},
		{name: "ip", args: []string{"addr", "add", gateway + "/" + mask, "dev", name}},
		{name: "ip", args: []string{"link", "set", name, "up"}},
		{name: "sysctl", args: []string{"-w", "net.ipv4.ip_forward=1"}},
		{name: "iptables", args: []string{"-t", "nat", "-A", "POSTROUTING", "-s", subnet, "-j", "MASQUERADE"}},
	}

	return runCommands(ctx, commands)
}

// DeleteBridge 删除网桥
func (n *NetworkConfigurator) DeleteBridge(ctx context.Context, name, subnet string) error {
	if err := validateNetName(name); err != nil {
		return err
	}
	if _, err := validateCIDR(subnet); err != nil {
		return err
	}
	commands := []commandSpec{
		{name: "iptables", args: []string{"-t", "nat", "-D", "POSTROUTING", "-s", subnet, "-j", "MASQUERADE"}, ignoreError: true},
		{name: "ip", args: []string{"link", "set", name, "down"}, ignoreError: true},
		{name: "ip", args: []string{"link", "del", name}, ignoreError: true},
	}

	return runCommands(ctx, commands)
}

// DisconnectContainer 断开容器网络
func (n *NetworkConfigurator) DisconnectContainer(ctx context.Context, vethHost string) error {
	if err := validateNetName(vethHost); err != nil {
		return err
	}
	commands := []commandSpec{
		{name: "ip", args: []string{"link", "del", vethHost}, ignoreError: true},
	}

	return runCommands(ctx, commands)
}

// AttachVethToContainer 将已创建的 veth peer 移入容器网络命名空间并配置 IP/路由
// veth pair 由 host 端预先创建，peer 名字为 vethHost+"p"
func (n *NetworkConfigurator) AttachVethToContainer(ctx context.Context, vethHost, ifName, containerIP, gateway, mask string, pid int) error {
	if err := validateNetName(vethHost); err != nil {
		return err
	}
	if err := validateNetName(ifName); err != nil {
		return err
	}
	if err := validateIPv4(containerIP); err != nil {
		return err
	}
	if err := validateIPv4(gateway); err != nil {
		return err
	}
	if err := validatePrefix(mask); err != nil {
		return err
	}
	if pid <= 0 {
		return fmt.Errorf("invalid pid: %d", pid)
	}
	peerName := vethHost + "p"
	if len(peerName) > 15 {
		peerName = vethHost[:14] + "p"
	}
	if err := validateNetName(peerName); err != nil {
		return err
	}
	pidStr := strconv.Itoa(pid)
	commands := []commandSpec{
		{name: "ip", args: []string{"link", "set", peerName, "netns", pidStr}},
		{name: "nsenter", args: []string{"-t", pidStr, "-n", "ip", "link", "set", peerName, "name", ifName}},
		{name: "nsenter", args: []string{"-t", pidStr, "-n", "ip", "addr", "add", containerIP + "/" + mask, "dev", ifName}},
		{name: "nsenter", args: []string{"-t", pidStr, "-n", "ip", "link", "set", ifName, "up"}},
		{name: "nsenter", args: []string{"-t", pidStr, "-n", "ip", "link", "set", "lo", "up"}},
		{name: "nsenter", args: []string{"-t", pidStr, "-n", "ip", "route", "add", "default", "via", gateway}},
	}
	return runCommands(ctx, commands)
}

// BlockInternetAccess 阻止容器访问外网（默认行为）。
// allowedCIDRs 用于保留同一题目 bridge 内部通信，不应放行宿主或局域网网段。
func (n *NetworkConfigurator) BlockInternetAccess(ctx context.Context, containerIP string, allowedCIDRs ...string) error {
	if err := validateIPv4(containerIP); err != nil {
		return err
	}
	commands := make([]commandSpec, 0, len(allowedCIDRs)+1)
	for _, cidr := range allowedCIDRs {
		cidr = strings.TrimSpace(cidr)
		if cidr == "" {
			continue
		}
		if _, err := validateCIDR(cidr); err != nil {
			return err
		}
		commands = append(commands, commandSpec{name: "iptables", args: []string{"-A", "FORWARD", "-s", containerIP, "-d", cidr, "-j", "ACCEPT"}})
	}
	commands = append(commands, commandSpec{name: "iptables", args: []string{"-A", "FORWARD", "-s", containerIP, "-j", "DROP"}})
	return runCommands(ctx, commands)
}

// UnblockInternetAccess 移除 BlockInternetAccess 添加的规则
func (n *NetworkConfigurator) UnblockInternetAccess(ctx context.Context, containerIP string, allowedCIDRs ...string) error {
	if err := validateIPv4(containerIP); err != nil {
		return err
	}
	commands := make([]commandSpec, 0, len(allowedCIDRs)+1)
	for _, cidr := range allowedCIDRs {
		cidr = strings.TrimSpace(cidr)
		if cidr == "" {
			continue
		}
		if _, err := validateCIDR(cidr); err != nil {
			return err
		}
		commands = append(commands, commandSpec{name: "iptables", args: []string{"-D", "FORWARD", "-s", containerIP, "-d", cidr, "-j", "ACCEPT"}, ignoreError: true})
	}
	commands = append(commands, commandSpec{name: "iptables", args: []string{"-D", "FORWARD", "-s", containerIP, "-j", "DROP"}, ignoreError: true})
	return runCommands(ctx, commands)
}

// BlockAgentAccess 阻止容器访问 guest-agent 端口（用于 --internet 模式）
func (n *NetworkConfigurator) BlockAgentAccess(ctx context.Context, containerIP, agentPort string) error {
	if err := validateIPv4(containerIP); err != nil {
		return err
	}
	if err := validatePort(agentPort); err != nil {
		return err
	}
	commands := []commandSpec{
		{name: "iptables", args: []string{"-A", "INPUT", "-s", containerIP, "-p", "tcp", "--dport", agentPort, "-j", "DROP"}},
	}
	return runCommands(ctx, commands)
}

// UnblockAgentAccess 移除 BlockAgentAccess 添加的规则
func (n *NetworkConfigurator) UnblockAgentAccess(ctx context.Context, containerIP, agentPort string) error {
	if err := validateIPv4(containerIP); err != nil {
		return err
	}
	if err := validatePort(agentPort); err != nil {
		return err
	}
	commands := []commandSpec{
		{name: "iptables", args: []string{"-D", "INPUT", "-s", containerIP, "-p", "tcp", "--dport", agentPort, "-j", "DROP"}, ignoreError: true},
	}
	return runCommands(ctx, commands)
}
