"""fdel 交互模式端到端集成测试（无需任何第三方库，直接 python scripts/test_interactive.py 运行）。

默认测试项目根目录下的 fdel.exe；也可通过环境变量 FDEL_EXE 指定其他二进制路径。
"""
import os
import shutil
import subprocess
import time

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
FDEL = os.environ.get("FDEL_EXE", os.path.join(ROOT, "fdel.exe"))
BASE = os.path.join(ROOT, ".test_sandbox", "interactive")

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


def make_dir(path, n):
    os.makedirs(os.path.join(path, "sub", "deep"), exist_ok=True)
    for i in range(n):
        with open(os.path.join(path, "sub", "deep", f"f{i}.js"), "w") as f:
            f.write("console.log(12345);\n" * 20)


def run_i(targets, stdin_text, extra=None):
    args = [FDEL, "-i"] + (extra or []) + targets
    p = subprocess.run(args, input=stdin_text, capture_output=True, text=True,
                       encoding="utf-8", errors="replace", cwd=BASE, timeout=60)
    return p


d1 = os.path.join(BASE, "t1")
make_dir(d1, 500)
p = run_i([d1], "n\n")
check(os.path.exists(d1), "输入 n 后目标文件夹完整保留")
check("已取消" in p.stdout and "待处理目标" not in p.stdout.split("取消")[-1], "显示了取消提示")
check("500" in p.stdout and "文件夹" in p.stdout, "确认前列出了文件数量详情")
check(d1 in p.stdout.split("开始只读扫描统计")[0], "只读扫描开始前已完整显示拖入文件夹的全路径")
check("[r]" not in p.stdout, "菜单不包含未启用的选项")

p = run_i([d1], "\n")
check(os.path.exists(d1), "直接回车默认取消，目标仍在")

p = run_i([d1], "asdf\n")
check(os.path.exists(d1), "乱输字符默认取消，目标仍在")

p = run_i([d1], "y\n")
check(not os.path.exists(d1), "输入 y 确认后目标被彻底删除")
check("处理结果汇总" in p.stdout and "所有目标均已彻底删除干净" in p.stdout, "删除后显示了友好的结果汇总")

d2 = os.path.join(BASE, "t2_dir")
f2 = os.path.join(BASE, "t2_file.txt")
make_dir(d2, 300)
with open(f2, "w") as f:
    f.write("hello")
p = run_i([d2, f2, os.path.join(BASE, "not_exist_xyz")], "y\n")
check(not os.path.exists(d2) and not os.path.exists(f2), "多目标下文件夹与普通文件都被删除")
check("不存在" in p.stdout and "文件]" in p.stdout, "正确跳过不存在路径并区分了文件/文件夹类型")

d3 = os.path.join(BASE, "t3")
make_dir(d3, 50)
p = subprocess.run([FDEL, "--dry-run", d3], capture_output=True, text=True, encoding="utf-8", errors="replace")
check("2 个目录" in p.stdout, "dry-run 正确统计出 2 个目录")
check(os.path.exists(d3), "dry-run 不删除文件")

p = subprocess.run([FDEL, d3], capture_output=True, text=True, encoding="utf-8", errors="replace", timeout=30)
check(not os.path.exists(d3), "普通非交互命令行调用不弹确认、直接删除（兼容脚本）")

d4 = os.path.join(BASE, "t4")
make_dir(d4, 2000)
logp = os.path.join(BASE, "d4.log")
p = run_i([d4], "d\n", extra=["--log-file=" + logp])
check(not os.path.exists(d4), "输入 d 后原目录路径立即释放")
deadline = time.time() + 30
left_trash = True
while time.time() < deadline:
    left_trash = any(name.startswith(".fdel-trash-") for name in os.listdir(BASE))
    if not left_trash:
        break
    time.sleep(0.3)
check(not left_trash, "后台隐藏进程把秒释放的垃圾目录彻底清理完毕")
if os.path.exists(logp):
    with open(logp, "rb") as fp:
        content = fp.read().decode("utf-8-sig", errors="replace")
    check("后台汇总" in content and "后台清理全部完成" in content, "秒释放日志中记录了后台清理汇总")

subprocess.run([FDEL, "-q", BASE], capture_output=True)
if os.path.exists(BASE):
    shutil.rmtree(BASE, ignore_errors=True)

print(f"\n交互模式集成测试完成: PASS={passed}, FAIL={failed}")
exit(0 if failed == 0 else 1)
