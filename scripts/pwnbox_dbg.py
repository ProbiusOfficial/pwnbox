"""pwnbox 联动调试：让 gdb.attach 开在 pwnbox 自己的分屏里（不依赖 tmux）。

用法：
    import pwnbox_dbg
    p = process('./pwn2.elf')
    pwnbox_dbg.attach_proc(p, gdbscript='b *0x401699\\nc')

原理：pwnbox 前端每 2s 轮询 /root/workspace/.pwnbox/req-*.json，发现请求就为当前页签
分屏，并在新 pane 里执行请求里的命令（gdb -p <pid> ...）。

attach 带确定性握手：写请求后轮询 /proc/<pid>/stat，等目标进程真的被 ptrace 停住
（状态 T/t）再返回，避免"脚本先发 payload、gdb 后到、进程已崩"的竞态。
"""
import json
import os
import time

DBG_DIR = os.environ.get("PWNBOX_DBG_DIR", "/root/workspace/.pwnbox")


def _submit(payload):
    os.makedirs(DBG_DIR, exist_ok=True)
    ts = int(time.time() * 1000)
    path = os.path.join(DBG_DIR, "req-%013d.json" % ts)
    tmp = path + ".tmp"
    with open(tmp, "w") as f:
        json.dump(payload, f)
    os.replace(tmp, path)          # 原子落盘，避免前端读到半截 JSON
    return path


def _proc_state(pid):
    try:
        with open("/proc/%d/stat" % pid) as f:
            return f.read().rsplit(") ", 1)[-1].split()[0]
    except (FileNotFoundError, ProcessLookupError, IndexError):
        return None


def wait_attached(pid, timeout=20):
    """等 gdb 真的把目标停住（ptrace stop 会让状态变 T/t）。"""
    if not pid:
        return False
    end = time.time() + timeout
    while time.time() < end:
        st = _proc_state(pid)
        if st is None:
            return False          # 进程已消失
        if st in ("T", "t"):
            return True
        time.sleep(0.1)
    return False


def attach(pid=None, exe=None, gdbscript=None, cwd=None, title=None,
           cmd=None, args=None, wait=True, timeout=20):
    """请求 pwnbox 分屏开一个 pwndbg 面板；默认阻塞到目标被停住为止。"""
    if cmd is None:
        bits = ["gdb", "-q"]
        if exe:
            bits.append(exe)
        if pid:
            bits += ["-p", str(pid)]
        if args:
            bits += list(args)
        if gdbscript:
            os.makedirs(DBG_DIR, exist_ok=True)
            script = os.path.join(DBG_DIR, "gdb-%d.gdb" % int(time.time() * 1000))
            with open(script, "w") as f:
                f.write(gdbscript)
            bits += ["-x", script]
        cmd = " ".join(bits)

    payload = {
        "cmd": cmd,
        "cwd": cwd or os.getcwd(),
        "pid": pid,
        "title": title or (os.path.basename(exe) if exe else "pwndbg"),
    }
    _submit(payload)
    if wait and pid:
        return wait_attached(pid, timeout)
    return True


def attach_proc(io, gdbscript=None, title=None, exe=None, wait=True, timeout=20):
    """对 pwntools 的 process() 直接联动；优先用 io.elf 的路径。"""
    pid = getattr(io, "pid", None)
    path = exe or getattr(getattr(io, "elf", None), "path", None)
    return attach(pid=pid, exe=path, gdbscript=gdbscript,
                  title=title or (os.path.basename(path) if path else "pwndbg"),
                  wait=wait, timeout=timeout)
