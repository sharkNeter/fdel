"""fdel 常驻审计日志端到端集成测试（python scripts/test_logging.py）。"""
import ctypes
import os
import shutil
import subprocess
import sys
import time

# 兼容英文等非中文 Windows 环境（默认 stdout 可能为 cp1252）：强制 UTF-8 输出
if hasattr(sys.stdout, "reconfigure"):
    sys.stdout.reconfigure(encoding="utf-8", errors="replace")
if hasattr(sys.stderr, "reconfigure"):
    sys.stderr.reconfigure(encoding="utf-8", errors="replace")

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
FDEL = os.environ.get("FDEL_EXE", os.path.join(ROOT, "fdel.exe"))
BASE = os.path.join(ROOT, ".test_sandbox", "logging")
DEFAULT_LOG = os.path.join(os.path.dirname(os.path.abspath(FDEL)), "logs", "fdel.log")

os.environ.pop("FDEL_LOG_FILE", None)
if os.path.exists(BASE):
    subprocess.run([FDEL, "-q", BASE], capture_output=True)
os.makedirs(BASE, exist_ok=True)

passed, failed = 0, 0


def check(cond, msg):
    global passed, failed
    if cond:
        passed += 1
        print(f"  [PASS] {msg}")
    else:
        failed += 1
        print(f"  [FAIL] {msg}")


def default_log_size():
    try:
        return os.path.getsize(DEFAULT_LOG)
    except FileNotFoundError:
        return 0


def read_default_appended(prev_size):
    with open(DEFAULT_LOG, "rb") as f:
        f.seek(prev_size)
        return f.read().decode("utf-8-sig", errors="replace")


def make_dir(path, n=100):
    os.makedirs(path, exist_ok=True)
    for i in range(n):
        with open(os.path.join(path, f"f{i}.js"), "w") as f:
            f.write("console.log('x');\n")


s0 = default_log_size()
d1 = os.path.join(BASE, "auto_log_target")
make_dir(d1, 80)
subprocess.run([FDEL, d1], capture_output=True)
appended = read_default_appended(s0)
check(not os.path.exists(d1), "默认模式目录已删除")
check(d1 in appended and "开始处理目标" in appended and "主程序执行完毕" in appended, "不加参数也会写入默认持久日志目录 logs\\fdel.log")
check("temp" not in DEFAULT_LOG.lower(), "默认日志路径不在 Temp 临时目录下")

s0 = default_log_size()
d2 = os.path.join(BASE, "cancel_target")
make_dir(d2, 30)
subprocess.run([FDEL, "-i", d2], input="n\n", text=True, capture_output=True)
appended = read_default_appended(s0)
check(os.path.exists(d2), "取消后文件未被删")
check("用户选择【取消删除】" in appended and "用户取消删除" in appended, "用户取消操作也如实写进日志")

s0 = default_log_size()
p = subprocess.run([FDEL, "C:\\"], capture_output=True, text=True)
appended = read_default_appended(s0)
check(p.returncode == 1, "拒绝删除 C:\\ 返回非零退出码")
check("安全策略拒绝处理" in appended and "拒绝" in appended, "安全拒绝尝试也写进日志")

custom1 = os.path.join(BASE, "custom_logs", "my_log_1.log")
d3 = os.path.join(BASE, "custom_target")
make_dir(d3, 40)
subprocess.run([FDEL, "--log-file", custom1, d3], capture_output=True)
check(os.path.exists(custom1) and d3 in open(custom1, encoding="utf-8-sig").read(), "--log-file 指定自定义路径生效")

custom2 = os.path.join(BASE, "custom_l_short.log")
env_custom = os.path.join(BASE, "env_log.log")
d4 = os.path.join(BASE, "short_l_target")
make_dir(d4, 20)
env = os.environ.copy()
env["FDEL_LOG_FILE"] = env_custom
subprocess.run([FDEL, "-l", custom2, d4], capture_output=True, env=env)
check(os.path.exists(custom2) and d4 in open(custom2, encoding="utf-8-sig").read(), "-l 短参数生效且优先于环境变量")
check(not os.path.exists(env_custom), "显式参数优先时环境变量路径不被写入")

env2 = os.environ.copy()
env2["FDEL_LOG_FILE"] = env_custom
d5 = os.path.join(BASE, "env_target")
make_dir(d5, 15)
subprocess.run([FDEL, d5], capture_output=True, env=env2)
check(os.path.exists(env_custom) and d5 in open(env_custom, encoding="utf-8-sig").read(), "环境变量 FDEL_LOG_FILE 配置生效")

custom_dry = os.path.join(BASE, "dry.log")
d6 = os.path.join(BASE, "dry_target")
make_dir(d6, 12)
subprocess.run([FDEL, "--dry-run", "-l", custom_dry, d6], capture_output=True)
dry_txt = open(custom_dry, encoding="utf-8-sig").read()
check(os.path.exists(d6) and "dry-run 只统计不删除" in dry_txt and d6 in dry_txt, "dry-run 只统计不删除且完整写入日志")

lock_dir = os.path.join(BASE, "locked_tree")
os.makedirs(lock_dir, exist_ok=True)
handles = []
locked_names = []
try:
    k32 = ctypes.windll.kernel32
    k32.CreateFileW.restype = ctypes.c_void_p
    k32.CreateFileW.argtypes = [ctypes.c_wchar_p, ctypes.c_ulong, ctypes.c_ulong, ctypes.c_void_p, ctypes.c_ulong, ctypes.c_ulong, ctypes.c_void_p]
    k32.CloseHandle.argtypes = [ctypes.c_void_p]
    INVALID = ctypes.c_void_p(-1).value
    for i in range(20):
        fp = os.path.join(lock_dir, f"locked_file_{i:02d}.dll")
        open(fp, "w").write("locked")
        h = k32.CreateFileW(fp, 0x80000000, 1, None, 3, 0x80, None)
        if h and h != INVALID:
            handles.append(h)
            locked_names.append(f"locked_file_{i:02d}.dll")
    custom_lock_log = os.path.join(BASE, "lock.log")
    p = subprocess.run([FDEL, "-r=0", "-l", custom_lock_log, lock_dir], capture_output=True, text=True, encoding="utf-8", errors="replace")
    log_txt = open(custom_lock_log, encoding="utf-8-sig").read() if os.path.exists(custom_lock_log) else ""
    dash_lines = [ln for ln in log_txt.splitlines() if "    - " in ln and "locked_file_" in ln]
    stderr_dash_lines = [ln for ln in p.stderr.splitlines() if ln.strip().startswith("- ")]
    check(all(name in log_txt for name in locked_names), "日志包含全部被锁文件的文件名")
    check(len(dash_lines) >= 20, f"日志中记录了全部未删明细（{len(dash_lines)} 条 >= 20）")
    check(len(stderr_dash_lines) <= 12, f"屏幕明细保持简洁（{len(stderr_dash_lines)} 条 <= 12）")
finally:
    for h in handles:
        ctypes.windll.kernel32.CloseHandle(h)

d7 = os.path.join(BASE, "detach_target")
make_dir(d7, 500)
custom_detach_log = os.path.join(BASE, "detach_all.log")
subprocess.run([FDEL, "-d", "-l", custom_detach_log, d7], capture_output=True)
check(not os.path.exists(d7), "-d 秒释放立即释放原目录")
deadline = time.time() + 40
content = ""
while time.time() < deadline:
    if os.path.exists(custom_detach_log):
        content = open(custom_detach_log, encoding="utf-8-sig", errors="replace").read()
        if "后台清理全部完成" in content:
            break
    time.sleep(0.3)
check("[主程序]" in content and "同卷改名移走成功" in content and "[后台清理]" in content and "后台清理全部完成" in content,
      "秒释放前台与后台记录写入同一日志文件且角色标签齐全")

subprocess.run([FDEL, "-q", BASE], capture_output=True)
if os.path.exists(BASE):
    shutil.rmtree(BASE, ignore_errors=True)

print(f"\n日志功能集成测试完成: PASS={passed}, FAIL={failed}")
exit(0 if failed == 0 else 1)
