# fdel — Windows 原生并行极速删除工具

![CI](https://github.com/sharkNeter/fdel/actions/workflows/ci.yml/badge.svg)

`fdel` 是一个专为 Windows 平台设计的快速删除工具，专门针对 **`node_modules`、`.venv` / `venv`、`target`** 这类“文件多、目录深、碎文件海量”的重灾区场景设计。

## 核心特性

- **原生 NT 相对句柄删除（默认 `ntrel` 引擎）**：对应 Linux `unlinkat` 模型 —— 每个目录只打开一次句柄，用 `NtOpenFile(RootDirectory=父目录句柄, 文件名)` + `FILE_DELETE_ON_CLOSE` 删除子项，理想路径每次删除只需 2 次系统调用，不必每次从盘符根重新解析全路径；枚举使用 `NtQueryDirectoryFile` 在**同一个句柄**上直接完成。
- **真正的多线程并行**：无界 LIFO 任务队列 + 引用计数自底向上收尾，杜绝 worker 饥饿死锁与“子目录没删完就删父目录”的竞态；默认并发数取 `CPU逻辑核数/2` 并限制在 `3~8`。
- **`--detach` 秒释放**：先用 `MoveFileExW` 同卷原子改名把目录移成 `.fdel-trash-<pid>-<seq>`，**几毫秒~零点几秒就把原路径让出来**（你可以立刻 `npm install`），真实文件由一个**无窗口后台隐藏子进程**耐心清理；自动归并清理历史遗留的 `.fdel-trash-*` 目录。
- **超长路径支持**：全程使用 `\\?\` 扩展长度路径，实测可正常删除**超过 980 字符**的深层嵌套路径。
- **链接安全**：遇到符号链接 / Junction（`FILE_ATTRIBUTE_REPARSE_POINT`）只删链接本身，绝不跟随进入目标目录；即使用户把链接本身作为根目标传入，也只删链接、不碰指向的真实目录。
- **拖拽安全确认**：直接把文件夹/文件拖到 `fdel.exe` 图标上时，会**先完整列出所有原始全路径 → 只读扫描统计大小与文件数（带单行不折行进度）→ 二次确认后才开始删除**；默认按回车取消，防手滑。
- **只读与锁文件处理**：只读属性通过 `FileDispositionInfoEx` 的 `IGNORE_READONLY_ATTRIBUTE` 直接忽略；遇到被进程占用的文件做毫秒级轻量重试（默认 2 次），不会**长退避卡死**，剩余未删项清晰列出并记入日志。
- **常驻审计日志**：任何运行（包括取消、dry-run、安全拦截、后台清理）都实时追加写入同一个日志文件，可审计“程序到底执行了什么操作”。

## 与常见删除方式的区别

| 方式                                  | 主要瓶颈                                                                                                                                         |
| ----------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------- |
| 资源管理器右键删除                           | 先完整扫描统计进度条、COM/Shell 扩展钩子、默认进回收站，路径超长易报错                                                                                                     |
| `Remove-Item -Recurse -Force`       | 走 Shell Provider 抽象层、逐条包装对象与错误流封装，额外开销极大                                                                                                     |
| `rimraf`（npm 专门删 `node_modules` 工具） | 经典版每条目额外 `lstat`；Node 异步 `fs` 受限于 libuv 默认 4 线程线程池；遇 EPERM/EBUSY 走指数退避重试与改名兜底易卡住；现代版 `fs.rmSync` 单线程且 libuv Windows 层每次删除前多开句柄查类型；Node 冷启动开销 |
| 旧式 `DeleteFileW` 全路径删除              | 每文件至少“打开-标记-关闭”3 次系统调用，且每次全路径逐级解析                                                                                                            |
| **`fdel`**                          | **单句柄 `NtQueryDirectoryFile` 枚举（免 `lstat`）+ 相对句柄 `NtOpenFile` 关闭即删 + 8 线程并行 + 可选秒释放**                                                        |

### 实测参考

测试环境：Windows 10 22H2，i7-10700（8C16T），E 盘 5400 转机械硬盘。

- 负载：21,400 个约 6.3KB 的真实感 JS 源码文件 + 5,302 个目录（约 207MB）：
  - 旧全路径 `DeleteFileW` 引擎：约 **37s**（576 文件/s）
  - 默认 `ntrel` 相对句柄引擎：约 **11s**（约 1,900 文件/s），**比旧引擎快约 3.3 倍**；叠加单句柄枚举与懒拼接优化后在同等负载下进一步稳定在 **6~7s** 区间。
- 在 NVMe SSD（H 盘）干净桌面环境中实测 10,000 个小文件：`cmd rd /s /q` 约 0.80s，`fdel` 默认并行删除约 0.26s（**快约 3 倍**）。

> 实际速度受磁盘类型（NVMe/HDD）、文件平均大小（是否大于 NTFS MFT 驻留阈值）、路径深度、文件占用情况等影响。



## 使用方法

### 1. 拖拽到图标（推荐交互模式）

把一个或多个文件夹/文件直接拖到 `fdel.exe` 图标上：

1. 先打印所有拖入项的**完整路径**，再逐个只读扫描统计（显示文件数、子目录数、链接数、大小）；
2. 二次确认菜单：
   - 输入 `y` 回车：立即并行删除（实时单行显示删除进度与当前目录）；
   - 输入 `d` 回车：秒释放模式（先移走让原路径立即可用，后台慢慢删）；
   - 输入 `n` 或**直接回车**（默认）：取消，什么都不删。

### 2. 终端命令

```bat
rem 并行删除多个目标
fdel.exe node_modules .venv venv

rem 秒释放模式：路径立即让出，后台隐藏进程清理（写完依赖包也不冲突）
fdel.exe -d node_modules && npm install

rem 只统计不删除
fdel.exe --dry-run node_modules

rem 在终端里手动开启交互确认
fdel.exe -i "E:\project\node_modules"
```

### 参数说明

| 参数                      | 说明                                                                       |
| ----------------------- | ------------------------------------------------------------------------ |
| `-d`, `--detach`        | 秒释放模式：同卷改名移走立即返回，后台隐藏子进程耐心清理真实文件                                         |
| `-n`, `--dry-run`       | 只统计不删除（文件数、目录数、大小、枚举速度）                                                  |
| `-j`, `--workers N`     | 并发线程数（默认逻辑核数/2，夹在 3~8 之间）                                                |
| `--engine MODE`         | 删除引擎：`ntrel`（默认，NT 相对句柄删除）、`win32`（传统 `DeleteFileW` 全路径）、`posix`（句柄忽略只读） |
| `-r`, `--retries N`     | 遇到占用时的前台重试次数（默认 2，3ms/6ms 极短退避）                                          |
| `--clean-trash`         | 顺手清理同级目录下历史遗留的 `.fdel-trash-<pid>-<seq>` 目录                              |
| `--allow-dot`           | 允许传入 `.` 等非常规目标（默认拒绝）                                                    |
| `-i`, `--interactive`   | 交互确认模式（拖拽时自动启用）                                                          |
| `-q`, `--quiet`         | 静默模式（屏幕只输出错误；审计日志仍写文件）                                                   |
| `--json`                | 输出 JSON 结果到标准输出（含 `files/dirs/links/bytes/errors/elapsed_ms`），审计日志仍写文件   |
| `-l`, `--log-file PATH` | 指定审计日志文件路径                                                               |
| `--log`                 | 兼容保留参数（现在不加它也始终写日志）                                                      |
| `--version`             | 显示版本                                                                     |

### 安全保护边界

- **拒绝危险目标**：磁盘根目录（如 `C:\`）、`C:\Windows`、用户主目录根、`Program Files`、`ProgramData`、当前工作目录本身均会被拒绝（退出码 `1`）并写入审计日志。
- **不越权、不杀进程**：遇到 ACL 权限不足或被其他进程锁死的文件，不会提权、不改 ACL、不强杀进程，仅保留剩余目录骨架、打印警告并列出样本路径；**默认退出码仍为 `0`**（方便 `fdel node_modules && npm install` 不被个别临时文件打断），脚本可通过 `--json` 中的 `errors` 字段判断是否完全删净。
- **后台清理机制**：`-d` 模式后台子进程使用 `posix` 引擎耐心重试（单文件约 5.5 秒耐心退避）；仍被锁死的残留目录保留在同级 `.fdel-trash-<pid>-<seq>` 下，下次执行 `-d` 或加 `--clean-trash` 会自动归并清理（目录名严格限定 `.fdel-trash-<纯数字>-<纯数字>`，绝不误匹配用户目录）。

## 审计日志

任何运行（包括取消、dry-run、安全拦截、后台清理）都会实时追加写入审计日志，每行带 `[时间戳] [角色] [pid] [级别]` 前缀，UTF-8 带 BOM（记事本直接打开不乱码），超过 **10MB** 自动轮转为 `fdel.log.old`。

路径优先级（从高到低）：

1. 命令行参数 `-l "路径"` 或 `--log-file "路径"`；
2. 环境变量 `FDEL_LOG_FILE`（适合 `setx` 永久自定义）；
3. 默认：**`fdel.exe` 所在目录下的 `logs\fdel.log`**（持久目录，不属于 Temp 不会被垃圾清理软件误删）；若 exe 目录无写权限自动回退 `%LOCALAPPDATA%\fdel\logs\fdel.log`。

`-d` 秒释放模式下前台与后台隐藏子进程写入同一个日志文件，分别用 `[主程序]` 和 `[后台清理]` 标记区分。

## 工程结构

```text
├── cmd/fdel/                  # CLI 入口与流程编排
├── internal/
│   ├── winapi/                # Win32 / NT 原生 API 封装、长路径、单句柄与相对句柄枚举/删除
│   ├── walker/                # 并行遍历删除引擎（队列、引用计数、重试策略、进度回调）
│   ├── safety/                # 安全黑名单、Explorer 父进程识别、垃圾目录名严格校验
│   ├── logger/                # 常驻审计日志
│   └── ui/                    # 控制台 UTF-8、列宽计算、单行进度显示、交互确认界面
├── scripts/                   # 一键构建脚本与端到端集成测试脚本
└── .github/workflows/         # GitHub Actions CI（windows-latest）
```

包依赖严格单向无环：`winapi` / `safety` ← `walker` ← `ui` ← `cmd/fdel`，`logger` 为独立基础包。单元测试跟随各包放置（`*_test.go`）。

## 测试与 CI

```bat
rem 单元测试（Windows 环境）
go test -timeout 180s ./...

rem 端到端集成测试（需先编译好 fdel.exe）
python scripts/test_interactive.py
python scripts/test_logging.py
```

仓库包含 GitHub Actions 工作流（`.github/workflows/ci.yml`），在 `windows-latest` 上自动执行 `go vet`、单元测试、`fdel.exe` 构建、两组 Python 集成测试，并上传 `fdel-windows-amd64` 编译产物。

## License

[MIT License](LICENSE)
