#!/usr/bin/env python3
import json
import os
import sys


def read_uptime():
    try:
        with open("/proc/uptime", "r", encoding="utf-8") as f:
            secs = int(float(f.read().split()[0]))
        h, rem = divmod(secs, 3600)
        m, _ = divmod(rem, 60)
        return f"{h}小时{m}分钟"
    except Exception:
        return "未知"


def read_mem():
    try:
        info = {}
        with open("/proc/meminfo", "r", encoding="utf-8") as f:
            for line in f:
                parts = line.split()
                if len(parts) >= 2:
                    info[parts[0].rstrip(":")] = int(parts[1])
        total_mb = info.get("MemTotal", 0) // 1024
        avail_mb = info.get("MemAvailable", 0) // 1024
        used_mb = max(0, total_mb - avail_mb)
        return f"已用{used_mb}MB，可用{avail_mb}MB（共{total_mb}MB）"
    except Exception:
        return "未知"


def read_load():
    try:
        l1, l5, _ = os.getloadavg()
        return f"{l1:.2f}/{l5:.2f}"
    except Exception:
        return "未知"


def main():
    try:
        _ = sys.stdin.readline()
    except Exception:
        pass
    un = os.uname()
    summary = (
        f"主机 {un.nodename}（{un.machine}）运行正常，"
        f"运行时长 {read_uptime()}，内存 {read_mem()}，系统负载 {read_load()}。"
    )
    print(json.dumps({"ok": True, "result": summary}, ensure_ascii=False))


if __name__ == "__main__":
    main()
