package rootfs

// guestHostname 是 VM 内部主机名，会出现在 shell 提示符 root@<hostname>。
const guestHostname = "helloctf-vm"

// prepareMemFS 在内存树中创建目录、符号链接与 init 等文件（不落盘）。
func prepareMemFS(fs *MemFS, agentBin []byte) {
	for _, d := range []string{
		"proc", "sys", "dev", "dev/pts", "dev/shm", "run", "tmp", "root",
		"usr/local/bin", "var/lib/containerd", "var/log", "etc/containerd",
	} {
		fs.mkdirAll(d, 0755)
	}
	fs.mergeSymlink("var/run", "/run")

	fs.mergeReg("usr/local/bin/guest-agent", agentBin, 0755)

	fs.mergeReg("etc/resolv.conf", []byte("nameserver 10.0.2.3\n"), 0644)
	fs.mergeReg("etc/hostname", []byte(guestHostname+"\n"), 0644)
	fs.mergeReg("etc/hosts", []byte("127.0.0.1\tlocalhost "+guestHostname+"\n::1\t\tlocalhost\n"), 0644)
	fs.mergeReg("etc/containerd/config.toml", []byte(containerdConfig), 0644)
	fs.mergeReg("init", []byte(initStage1), 0755)
	fs.mergeReg("sbin/init-real", []byte(initStage2), 0755)
}

const containerdConfig = `version = 2
root = "/var/lib/containerd"
state = "/run/containerd"
[grpc]
  address = "/run/containerd/containerd.sock"
[plugins."io.containerd.grpc.v1.cri".containerd]
  default_runtime_name = "runc"
  snapshotter = "overlayfs"
[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc]
  runtime_type = "io.containerd.runc.v2"
[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc.options]
  SystemdCgroup = false
`

const initStage1 = `#!/bin/sh
mount -t proc proc /proc
mount -t sysfs sysfs /sys
mount -t devtmpfs devtmpfs /dev
mount -t tmpfs -o size=512m tmpfs /mnt
cp -a /bin /sbin /usr /lib /etc /var /root /home /tmp /mnt/ 2>/dev/null || true
mkdir -p /mnt/proc /mnt/sys /mnt/dev /mnt/run /mnt/tmp /mnt/mnt
exec switch_root /mnt /sbin/init-real
`

const initStage2 = `#!/bin/sh
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

mount -t proc proc /proc
mount -t sysfs sysfs /sys
mount -t devtmpfs devtmpfs /dev
mkdir -p /dev/pts /dev/shm /run /tmp
mount -t devpts devpts /dev/pts
mount -t tmpfs tmpfs /run
mount -t tmpfs tmpfs /tmp
mkdir -p /sys/fs/cgroup
mount -t cgroup2 cgroup2 /sys/fs/cgroup 2>/dev/null || true

hostname helloctf-vm

modprobe virtio_net 2>/dev/null || true
modprobe virtio_blk 2>/dev/null || true
modprobe ext4 2>/dev/null || true
modprobe overlay 2>/dev/null || true
modprobe 9pnet_virtio 2>/dev/null || true
modprobe netfs 2>/dev/null || true
modprobe fscache 2>/dev/null || true
modprobe 9p 2>/dev/null || true
modprobe rng_core 2>/dev/null || true
modprobe virtio_rng 2>/dev/null || true
modprobe veth 2>/dev/null || true
modprobe tun 2>/dev/null || true
modprobe br_netfilter 2>/dev/null || true
modprobe nf_conntrack 2>/dev/null || true
modprobe nf_nat 2>/dev/null || true
modprobe nf_tables 2>/dev/null || true
modprobe nft_compat 2>/dev/null || true
modprobe nft_ct 2>/dev/null || true
modprobe nft_chain_nat 2>/dev/null || true
modprobe nft_nat 2>/dev/null || true
modprobe nft_masq 2>/dev/null || true
modprobe xt_MASQUERADE 2>/dev/null || true
modprobe xt_tcpudp 2>/dev/null || true
modprobe xt_multiport 2>/dev/null || true
modprobe xt_conntrack 2>/dev/null || true
modprobe qemu_fw_cfg 2>/dev/null || true

# QEMU 提供 virtio-rng 后，尽早把硬件随机源喂给内核，避免 containerd
# 解包/启动流程在 crypto/rand 上长时间阻塞。
if [ -r /dev/hwrng ]; then
	dd if=/dev/hwrng of=/dev/urandom bs=32 count=1 2>/dev/null || true
fi

# 挂载 host 镜像目录（9p virtio，只读）
if grep -q hostimages /sys/bus/virtio/drivers/9pnet_virtio/*/mount_tag 2>/dev/null; then
	mkdir -p /mnt/hostimages
	mount -t 9p -o trans=virtio,version=9p2000.L,ro hostimages /mnt/hostimages 2>/dev/null && \
		echo "[init] Host images mounted via 9p at /mnt/hostimages"
fi

ip link set lo up
iface=""
for i in $(seq 1 20); do
	for n in /sys/class/net/*; do
		n=$(basename "$n")
		[ "$n" = "lo" ] && continue
		iface=$n
		break 2
	done
	sleep 0.5
done
if [ -n "$iface" ]; then
	ip link set "$iface" up
	ip addr flush dev "$iface" 2>/dev/null || true
	ip addr add 10.0.2.15/24 dev "$iface"
	ip route add default via 10.0.2.2 dev "$iface" 2>/dev/null || ip route add default via 10.0.2.2 2>/dev/null || true
fi

# 挂载虚拟磁盘（guest-agent 用 syscall.Mount，busybox mount 不支持 ext4）
/usr/local/bin/guest-agent --mount-disk 2>/dev/null || true

echo "[init] Starting containerd..."
mkdir -p /var/log
# 把 containerd 输出经 guest-agent --log-relay 实时写入 /var/log/containerd.log 并加前缀输出到串口，
# 这样 guest-agent 就绪前也能从 VM 串口看到 containerd 的启动进度。
containerd -c /etc/containerd/config.toml 2>&1 | /usr/local/bin/guest-agent --log-relay --prefix containerd --tee /var/log/containerd.log &

find_containerd_pid() {
	for p in /proc/[0-9]*; do
		[ -r "$p/comm" ] || continue
		if [ "$(cat "$p/comm" 2>/dev/null)" = "containerd" ]; then
			echo "${p#/proc/}"
			return 0
		fi
	done
	return 1
}

fmt_kb() {
	tenths=$(( ($1 * 10 + 1023) / 1024 ))
	echo "$((tenths / 10)).$((tenths % 10)) KB"
}

# TCG 软件模拟下 containerd 启动可能超过 30s：最长等待 300s（每 0.5s 一次），
# 每 10s 输出带存活证据的心跳（containerd PID 存活 + 日志文件大小）。
wait_start=$(date +%s)
last_report=$wait_start
socket_ready=0
for i in $(seq 1 600); do
	[ -S /run/containerd/containerd.sock ] && { socket_ready=1; break; }
	now=$(date +%s)
	waited=$((now - wait_start))
	if [ $((now - last_report)) -ge 10 ]; then
		last_report=$now
		cpid=$(find_containerd_pid || true)
		if [ -f /var/log/containerd.log ]; then
			log_bytes=$(wc -c < /var/log/containerd.log 2>/dev/null | tr -d ' ')
		else
			log_bytes=0
		fi
		log_bytes=${log_bytes:-0}
		log_size=$(fmt_kb "$log_bytes")
		if [ -n "$cpid" ]; then
			cstate="alive"
			[ -d "/proc/$cpid" ] || cstate="exited"
		elif [ "$waited" -ge 20 ]; then
			cstate="not found (exited?)"
		else
			cstate="starting"
		fi
		echo "[init] waiting for containerd.sock ... ${waited}s · containerd pid=${cpid:-?} ${cstate} · /var/log/containerd.log ${log_size}"
		if [ "$cstate" = "exited" ] || [ "$cstate" = "not found (exited?)" ]; then
			echo "[init] containerd exited before socket was ready"
			break
		fi
	fi
	sleep 0.5
done
if [ "$socket_ready" = "1" ]; then
	now=$(date +%s)
	waited=$((now - wait_start))
	if [ -f /var/log/containerd.log ]; then
		log_bytes=$(wc -c < /var/log/containerd.log 2>/dev/null | tr -d ' ')
	else
		log_bytes=0
	fi
	log_bytes=${log_bytes:-0}
	log_size=$(fmt_kb "$log_bytes")
	echo "[init] containerd socket ready（等待 ${waited}s · /var/log/containerd.log ${log_size}）"
else
	echo "[init] containerd socket wait ended without socket"
fi

AGENT_TOKEN=""
HOST_REGISTRY_PORT=""
FWCFG_AGENT_TOKEN="/sys/firmware/qemu_fw_cfg/by_name/opt/gamebox/agent_token/raw"
if [ -r "$FWCFG_AGENT_TOKEN" ]; then
	AGENT_TOKEN="$(tr -d '\000\r\n' < "$FWCFG_AGENT_TOKEN")"
fi
for arg in $(cat /proc/cmdline); do
	case "$arg" in
		gamebox.agent_token=*) [ -z "$AGENT_TOKEN" ] && AGENT_TOKEN="${arg#gamebox.agent_token=}" ;;
		gamebox.host_registry_port=*) HOST_REGISTRY_PORT="${arg#gamebox.host_registry_port=}" ;;
	esac
done

echo "[init] Starting guest-agent..."
CONTAINERD_SOCKET=/run/containerd/containerd.sock AGENT_PORT=9090 AGENT_TOKEN="$AGENT_TOKEN" HOST_REGISTRY_PORT="$HOST_REGISTRY_PORT" /usr/local/bin/guest-agent &
echo "[init] VM ready."

exec /bin/sh
`
