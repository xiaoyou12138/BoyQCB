# v1.3.3-rc.2-range.5 一键部署测试包（修复内置 ffmpeg 7 兼容）

- 构建时间：2026-12-24 19:38（Asia/Shanghai）
- 源码基线：`abb084e` + 当前工作区 `range.3/4/5` 修复
- 用途：临时测试，不是正式发布；解压即用，包内已带 `ffmpeg`/`ffprobe`
- 针对报错：`ffmpeg 切点分析失败: signal: segmentation fault -vsync is deprecated. Use -fps_mode ...`
- 上一版 `range.4` 可以不用了。

## 产物与 SHA-256

| 平台 | 文件 | SHA-256 |
| --- | --- | --- |
| Linux amd64 zip | `output/releases/Boyqcb-v1.3.3-rc.2-range.5-linux-amd64.zip` | `72634fdf590484e64e9243fcb0eb877a1b6a0cbd7a6c7b0a674711299eae02b8` |
| Linux amd64 tar.gz | `output/releases/Boyqcb-v1.3.3-rc.2-range.5-linux-amd64.tar.gz` | `98e634c51042ee88d3c990ab2c329e3021e9bb702db6f758bd1d08ce0b1e2da2` |
| Windows x64 zip | `output/releases/Boyqcb-v1.3.3-rc.2-range.5-windows-amd64.zip` | `625fad30aaa42b2b52ec311d2df9e25c9509cb449fe1e56c4aef17ace7e39933` |

包内仍有 `SHA256SUMS.txt`（对包内所有文件逐项校验）。Windows zip 约 58 MB，Linux 约 66 MB；**不携带**站点规则、标记、缓存或日志。

## 本版修复

`range.4` 的 Linux 包内置 ffmpeg **7.0.2**。ffmpeg 7 已不推荐/部分构建不再接受旧的数字参数 `-vsync 0`，会打印弃用警告并崩溃。现在：

- **ffmpeg 版本 ≥ 5**：切点分析和缩略帧提取改用 `-fps_mode passthrough`；
- **旧 ffmpeg（如 Windows 包内 2018 构建）**：仍用 `-vsync 0`；
- 通过 `ffmpeg -version` 自动识别主版本；其他逻辑不变（模板匹配、裁剪重编码不依赖该参数）。

这也说明不是 Debian 12 / x86_64 “不支持 ffmpeg 7”，而是旧命令参数与 7 版本不兼容。`range.5` 的 Linux 包仍然内置同一份 ffmpeg 7.0.2 静态构建，启动方式不变。如果服务器 CPU 指令集异常导致内建 7.0.2 仍然无法运行时，再考虑换用旧版静态 ffmpeg。

## 包内工具

- Linux：`tools/ffmpeg`、`tools/ffprobe`（7.0.2 static amd64）+ 许可证文件
- Windows：`tools/ffmpeg.exe`、`tools/ffprobe.exe`（本地既有构建）+ GPLv3 文件
- 启动脚本：Linux `start.sh`（`ADDR=127.0.0.1:18098 ./start.sh` 可换端口）、Windows `start.bat`

查找顺序仍是 `QCB_FFMPEG/QCB_FFPROBE` → exe 同目录/`tools/` 等 → PATH → 常见路径，因此内置 `tools/` 自动生效；无需 `apt install ffmpeg`。

## 升级已有实例（Linux 宝塔）

1. 停止旧服务；
2. 保留原 `data/`；
3. 用本包 `Boyqcb` 覆盖旧主程序，把 `tools/` 复制到主程序同级目录；
4. 重启服务，再点「列出切点」。

不用重新解析，也不用再手工装 ffmpeg。

## 已验证

- 代码：`go build ./...`、`go vet ./...` 通过；`TestMediaExecPath*`、`TestFFmpegMajorFromVersion`、`TestVideoFPSArgsByMajor`、`TestDetectShotCutsRealBoundaries`、真实模板测试通过。
- 版本分支测试：4.x/2018 → `-vsync 0`；5.x/7.x → `-fps_mode passthrough`。
- 真实切点测试仍返回：`seg-150 → 3.92`、`seg-151 → 10.68`、`seg-450 → 4.00`。
- **Windows 包内 exe + 包内 `tools/`，PATH 清空**：版本返回 `1.3.3-rc.2-range.5`；登录 200、真实夹具解析 200、`/api/test/cuts` 返回 200 及 `[0, 3.92, 4.64, …, 13.103]`（走旧 ffmpeg 的 `-vsync 0` 分支）。
- zip/tar 结构与包内 SHA-256SUMS 全部校验通过；Linux zip/tar 内 `Boyqcb`、`ffmpeg`、`ffprobe` 为 ELF64 x86-64，zip/tar 保存 755 权限。

说明：当前 Windows 验证主机不能直接执行 Linux 二进制；Linux 包做了 ELF 架构/权限/完整性校验。ffmpeg 7 参数分支由单元测试和版本输出逻辑验证，未能在本机直接运行 Linux ffmpeg 7.0.2（上一次运行是用户服务器复现）。若 Linux 包仍报错，请把界面完整报错发我，我会改用旧版静态 ffmpeg 4.4 作为包内工具。

## 已知限制

- 切点检测仍是硬切辅助，快切/渐变素材可能漏；用「看起点/看终点」核对。
- 模板只匹配同一创意素材；换广告素材要另学模板。
- 单段内部“中间广告”保守整段丢弃；首播首次裁剪约 1–1.5 s/段，之后缓存毫秒级。
- 未签名临时构建。
