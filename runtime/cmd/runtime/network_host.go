package main

import (
	"context"
	"fmt"
	"strings"

	agentv1 "pwnbox/runtime/api/agent/v1"
	"pwnbox/runtime/pkg/container"
	"pwnbox/runtime/pkg/network"
)

func isUserBridgeNetwork(name string) bool {
	n := strings.TrimSpace(strings.ToLower(name))
	return n != "" && n != "host" && n != "none"
}

func cidrPrefix(cidr string) string {
	parts := strings.Split(cidr, "/")
	if len(parts) == 2 {
		return parts[1]
	}
	return "24"
}

// hydrateBridgeNetworking wires a user-defined bridge network: restores IPAM from disk, connects veth in the guest, and fills cfg.
func hydrateBridgeNetworking(ctx context.Context, store *container.StateStore, client agentv1.AgentServiceClient, netName string, containerID string, cfg *agentv1.ContainerConfig) error {
	if !isUserBridgeNetwork(netName) {
		return nil
	}
	if _, err := store.GetNetwork(netName); err != nil {
		return fmt.Errorf("network %q not found (create with: runtime network create %s)", netName, netName)
	}

	mgr := network.NewManagerWithExecutor(&network.GuestAgentExecutor{Client: client})

	nets, err := store.ListNetworks()
	if err != nil {
		return err
	}
	conts, err := store.ListContainers()
	if err != nil {
		return err
	}
	for _, n := range nets {
		var eps []network.RestoredEndpoint
		for _, c := range conts {
			if c.Network == n.Name && c.IP != "" {
				eps = append(eps, network.RestoredEndpoint{
					ContainerID: c.ID,
					IP:          c.IP,
					VethHost:    c.NetworkVethHost,
				})
			}
		}
		if err := mgr.RestoreBridge(n.Name, n.Subnet, eps); err != nil {
			return err
		}
	}

	ep, err := mgr.ConnectContainer(ctx, netName, containerID)
	if err != nil {
		return err
	}
	ns, err := store.GetNetwork(netName)
	if err != nil {
		return err
	}

	cfg.NetworkMode = netName
	cfg.NetworkBridgeIf = network.BridgeInterfaceName(netName)
	cfg.NetworkIp = ep.IP.String()
	cfg.NetworkGateway = ns.Gateway
	cfg.NetworkPrefix = cidrPrefix(ns.Subnet)
	cfg.NetworkVethHost = ep.VethHost
	return nil
}

// repairBridgeNetworksAfterVMStart VM 重启后 guest 内核态（bridge/veth/iptables）全部丢失，
// 按 host 持久化状态对 guest 中仍存在的容器幂等重建网络，已存在的设备跳过。
// 尽力而为：单个网络/容器失败不影响其余，返回首个错误供调用方记日志。
func repairBridgeNetworksAfterVMStart(ctx context.Context, store *container.StateStore, client agentv1.AgentServiceClient, vmName string, inGuest map[string]bool) error {
	nets, err := store.ListNetworks()
	if err != nil {
		return err
	}
	netByName := make(map[string]*container.NetworkState, len(nets))
	for _, n := range nets {
		if n != nil {
			netByName[n.Name] = n
		}
	}
	conts, err := store.ListContainers()
	if err != nil {
		return err
	}
	executor := &network.GuestAgentExecutor{Client: client}
	bridgeErr := make(map[string]error)
	var firstErr error
	for _, c := range conts {
		if c == nil || c.VMName != vmName || !inGuest[c.ID] || !isUserBridgeNetwork(c.Network) || c.NetworkVethHost == "" {
			continue
		}
		ns := netByName[c.Network]
		if ns == nil {
			continue
		}
		brName := network.BridgeInterfaceName(c.Network)
		if err, tried := bridgeErr[c.Network]; tried {
			if err != nil {
				continue
			}
		} else {
			cmds := []string{
				fmt.Sprintf("ip link add %s type bridge 2>/dev/null || true", brName),
				fmt.Sprintf("ip addr add %s/%s dev %s 2>/dev/null || true", ns.Gateway, cidrPrefix(ns.Subnet), brName),
				fmt.Sprintf("ip link set %s up", brName),
				"echo 1 > /proc/sys/net/ipv4/ip_forward",
				fmt.Sprintf("iptables -t nat -C POSTROUTING -s %s -j MASQUERADE 2>/dev/null || iptables -t nat -A POSTROUTING -s %s -j MASQUERADE", ns.Subnet, ns.Subnet),
			}
			err = executor.Execute(ctx, cmds)
			bridgeErr[c.Network] = err
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("restore bridge %s: %w", c.Network, err)
				}
				continue
			}
		}
		veth := c.NetworkVethHost
		cmds := []string{
			fmt.Sprintf("ip link show %s >/dev/null 2>&1 || { ip link add %s type veth peer name %s && ip link set %s master %s && ip link set %s up; }",
				veth, veth, veth+"p", veth, brName, veth),
		}
		if err := executor.Execute(ctx, cmds); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("restore veth %s: %w", veth, err)
		}
	}
	return firstErr
}
