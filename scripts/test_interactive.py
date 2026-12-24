"""fdel 交互模式端到端集成测试。

用法：
  python scripts/test_interactive.py              # 顺序运行全部 17 个用例
  python scripts/test_interactive.py --only 3     # 只运行第 3 号用例（供 CI 单步定位）

默认测试项目根目录下的 fdel.exe；可通过环境变量 FDEL_EXE 指定其他二进制。
"""
import os
import shutil
import subprocess
import sys
import time

# 兼容英文等非中文 Windows 环境（如 GitHub Actions en-US 镜像默认 stdout 为 cp1252）：强制 UTF-8 输出
if hasattr(sys.stdout, "reconfigure"):
    sys.stdout.reconfigure(encoding="utf-8", errors="replace")
if hasattr(sys.stderr, "reconfigure"):
    sys.stderr.reconfigure(encoding="utf-8", errors="replace")

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
FDEL = os.environ.get("FDEL_EXE", os.path.join(ROOT, "fdel.exe"))
BASE = os.path.join(ROOT, ".test_sandbox", "interactive")

os.environ.pop("FDEL_LOG_FILE", None)


def reset_sandbox():
    if os.path.exists(BASE):
        subprocess.run([FDEL, "-q", BASE], capture_output=True)
    if os.path.exists(BASE):
        shutil.rmtree(BASE, ignore_errors=True)
    os.makedirs(BASE, exist_ok=True)


def make_dir(path, n):
    os.makedirs(os.path.join(path, "sub", "deep"), exist_ok=True)
    for i in range(n):
        with open(os.path.join(path, "sub", "deep", f"f{i}.js"), "w") as f:
            f.write("console.log(12345);\n" * 20)


def run_i(targets, stdin_text, extra=None):
    args = [FDEL, "-i"] + (extra or []) + targets
    return subprocess.run(args, input=stdin_text, capture_output=True, text=True,
                          encoding="utf-8", errors="replace", cwd=BASE, timeout=60)


# ==================== 17 个独立用例 ====================

def case01():
    d1 = os.path.join(BASE, "t1")
    make_dir(d1, 500)
    p = run_i([d1], "n\n")
    assert os.path.exists(d1), "输入 n 后目标未被保留"
    assert "已取消" in p.stdout and "待处理目标" not in p.stdout.split("取消")[-1], "缺少取消提示"


def case02():
    d1 = os.path.join(BASE, "t1")
    assert os.path.exists(d1), "前置目录 t1 不存在（需先运行 case01）"
    p = run_i([d1], "n\n")
    assert "500" in p.stdout and "文件夹" in p.stdout, "未列出文件数量详情"


def case03():
    d1 = os.path.join(BASE, "t1")
    assert d1 in run_i([d1], "n\n").stdout.split("开始只读扫描统计")[0], "扫描前未显示完整路径"


def case04():
    d1 = os.path.join(BASE, "t1")
    assert "[r]" not in run_i([d1], "n\n").stdout, "菜单包含未启用选项"


def case05():
    d1 = os.path.join(BASE, "t1")
    run_i([d1], "\n")
    assert os.path.exists(d1), "直接回车未默认取消"


def case06():
    d1 = os.path.join(BASE, "t1")
    run_i([d1], "asdf\n")
    assert os.path.exists(d1), "乱输字符未默认取消"


def case07():
    d1 = os.path.join(BASE, "t1")
    p = run_i([d1], "y\n")
    assert not os.path.exists(d1), "输入 y 后目录未删除"
    assert "处理结果汇总" in p.stdout and "所有目标均已彻底删除干净" in p.stdout, "缺少完成汇总: " + p.stdout[-300:]


def case08():
    d2 = os.path.join(BASE, "t2_dir")
    f2 = os.path.join(BASE, "t2_file.txt")
    make_dir(d2, 300)
    with open(f2, "w") as f:
        f.write("hello")
    p = run_i([d2, f2, os.path.join(BASE, "not_exist_xyz")], "y\n")
    assert not os.path.exists(d2) and not os.path.exists(f2), "多目标未删干净"
    assert "不存在" in p.stdout and "文件]" in p.stdout, "未正确区分文件/跳过不存在"


def case09():
    d3 = os.path.join(BASE, "t3")
    make_dir(d3, 50)
    p = subprocess.run([FDEL, "--dry-run", d3], capture_output=True, text=True, encoding="utf-8", errors="replace")
    assert "2 个目录" in p.stdout, "dry-run 目录数不对: " + p.stdout
    assert os.path.exists(d3), "dry-run 删除了文件"


def case10():
    d3 = os.path.join(BASE, "t3")
    assert os.path.exists(d3), "前置目录 t3 不存在（需先运行 case09）"
    p = subprocess.run([FDEL, d3], capture_output=True, text=True, encoding="utf-8", errors="replace", timeout=30)
    assert not os.path.exists(d3), "非交互模式未直接删除: " + p.stdout


def case11():
    d4 = os.path.join(BASE, "t4")
    make_dir(d4, 2000)
    time.sleep(2.0)
    logp = os.path.join(BASE, "d4.log")
    p = run_i([d4], "d\n", extra=["--log-file=" + logp])
    assert not os.path.exists(d4), "输入 d 后目录未释放/删除"


def case12():
    d4 = os.path.join(BASE, "t4")
    deadline = time.time() + 60
    left_trash = True
    while time.time() < deadline:
        left_trash = any(name.startswith(".fdel-trash-") for name in os.listdir(BASE))
        if not left_trash:
            break
        time.sleep(0.3)
    assert not left_trash, "垃圾目录未清理完毕"


def case13():
    logp = os.path.join(BASE, "d4.log")
    content = open(logp, "rb").read().decode("utf-8-sig", errors="replace") if os.path.exists(logp) else ""
    ok = ("后台清理全部完成" in content or "回退原地并行删除" in content or "原地并行删除" in content)
    assert ok, "日志未记录秒释放后台或回退结果"


CASES = [
    (1, "cancel_n_preserves_folder", case01),
    (2, "preview_shows_file_count", case02),
    (3, "preview_shows_fullpath_before_scan", case03),
    (4, "menu_options_valid", case04),
    (5, "empty_enter_cancels", case05),
    (6, "invalid_input_cancels", case06),
    (7, "confirm_y_deletes_and_summary", case07),
    (8, "multi_targets_mixed_types", case08),
    (9, "dry_run_counts_dirs", case09),
    (10, "noninteractive_direct_delete", case10),
    (11, "detach_d_releases_path", case11),
    (12, "detach_leftovers_cleaned", case12),
    (13, "detach_log_records_result", case13),
]


def main():
    only = None
    if "--only" in sys.argv:
        i = sys.argv.index("--only")
        only = int(sys.argv[i + 1])

    reset_sandbox()
    # 单独跑一个用例时，保证有依赖的前置目录存在：先静默补跑它的前置依赖
    deps = {2: [1], 3: [1], 4: [1], 5: [1], 6: [1], 7: [1], 10: [9], 12: [11], 13: [11]}

    selected = [c for c in CASES if only is None or c[0] == only]
    if only is not None and only in deps:
        for dep_id in deps[only]:
            fn = next(f for cid, _, f in CASES if cid == dep_id)
            # 若只跑到 case11 准备 d4，不重复等待过久，只构造前置目录
            fn()
        # 清理依赖运行标记影响：case07 会删掉 t1 等不影响目标用例

    passed, failed = 0, 0
    for cid, name, fn in selected:
        try:
            fn()
            passed += 1
            print(f"  [PASS] Case {cid:02d} {name}")
        except Exception as e:
            failed += 1
            print(f"  [FAIL] Case {cid:02d} {name} -> {type(e).__name__}: {e}")

    # 清理沙盒（case12 可能还在等后台清理，先确保后台不在用沙盒再清）
    subprocess.run([FDEL, "-q", BASE], capture_output=True, timeout=60)
    print(f"\n交互模式集成测试完成: PASS={passed}, FAIL={failed}")
    return 0 if failed == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
