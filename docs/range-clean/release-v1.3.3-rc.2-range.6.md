# v1.3.3-rc.2-range.6 一键部署测试包（切点去滤镜 + 浏览器手选 + 旧版内置工具）

- 构建时间：2026-12-24 21:25（Asia/Shanghai）
- 源码基线：`abb084e` + 当前工作区 range.3–6 修复
- 用途：临时测试，不是正式发布
- 针对用户反馈：`range.5` 仍出现 `ffmpeg 切点分析失败: signal: segmentation fault`（即使已经使用 `-fps_mode`）。

## 产物与 SHA-256

| 平台 | 文件 | SHA-256 |
| --- | --- | --- |
| Linux amd64 zip | `output/releases/Boyqcb-v1.3.3-rc.2-range.6-linux-amd64.zip` | `1e4aabc8d7d07cb31708db637136e6105d27ae5c2e7d1bdce472f76103f06173` |
| Linux amd64 tar.gz | `output/releases/Boyqcb-v1.3.3-rc.2-range.6-linux-amd64.tar.gz` | `b5cc5ae2e9f917e614a81c42ac75400b920a9cd251679716154511133f23687c` |
| Windows x64 zip | `output/releases/Boyqcb-v1.3.3-rc.2-range.6-windows-amd64.zip` | `8b49bf712a760d4f4b4fbdc1c820ee15fd396f47e7ce8e2c266e64e53f0ee8d8` |

包内均有 `SHA256SUMS.txt`；Windows zip 约 58 MB，Linux 约 59 MB。**不含**站点规则、标记、缓存、日志。

## 本版三处改动

### 1. 切点算法不再调用 ffmpeg 的 scene/showinfo 滤镜

`range.5` 虽然把 `-vsync 0` 换成了 `-fps_mode passthrough`，但在用户的 Debian 12 上仍然 SIGSEGV。因此现在：

- ffmpeg 只做解码：输出 32×18 灰度 rawvideo 帧（**不再用** `select(scene)/showinfo` 滤镜）；
- Go 读取帧，计算相邻帧的平均绝对差（0..255），取局部峰：
  - 阈值 10/255、最小间隔 0.2 s、最多 14 个候选；
  - 加上起点 0 和段声明时长作为候选。
- 真实样本验证（25 fps）：
  - 第 150 段 → 含 `3.920`、`10.680`、`11.960`、`13.103` 等 9 个候选；
  - 第 151 段 → 含 `0.880`、`3.720`、`5.280`、`10.680`、`12.920` 等；
  - 第 450 段 → 含 `4.000`、`10.760`、`12.040` 等。
- 该路只需要 ffmpeg 能正常解码（裁剪和模板本来就需要）。如果 ffmpeg 连解码都崩溃，仍有下面的浏览器手选兜底。

### 2. 完全不依赖服务端 ffmpeg 的浏览器手选

段内工具条新增：

- 「看起点 / 看终点」（原有）：加载 `raw=1` 原始单段并定位暂停；
- 「取当前为起点 / 取当前为终点」：把 `video.currentTime` 直接写入起/止秒；
- 「上一帧 / 下一帧」：每次 ±0.04 s（约 1 帧@25fps）。

「列出切点」失败时，结果区会明确提示不用等它，给出上面的手选流程，不再卡死。`video.currentTime` 时间轴与段内首帧=0 的约定一致，可直接用于 `start/end`。

### 3. Linux 包内置更老的静态 ffmpeg

- Linux：`tools/ffmpeg` **4.1.0** + `tools/ffprobe` **5.2.0**（npm `@ffmpeg-installer/linux-x64@4.1.0` / `@ffprobe-installer/linux-x64@5.2.0`，GPLv3，静态 ELF x86-64、无 PT_INTERP）。
  - 两者均包含 libx264、aac、trim、scale/force_original_aspect_ratio 所需能力（二进制 strings/metadata 校验）。
- Windows：仍为本地 2018 ffmpeg + gyan 2023 ffprobe。
- 程序仍按版本自动选 `-fps_mode`/`-vsync`；旧版工具走 `-vsync 0` 分支。

## 启动/升级

Linux 服务器（宝塔等）：

1. 停止旧 Go 项目；
2. 保留旧目录 `data/`；
3. 用本包 `Boyqcb` 覆盖旧主程序，用本包 `tools/` 覆盖旧 `tools/`；
4. 重新启动（或 `./start.sh` / `ADDR=127.0.0.1:18098 ./start.sh`）。

Windows：覆盖 exe + 复制 `tools\`；双击 `start.bat` 或直接运行 exe。路径不需要设置；程序会从同目录 `tools/` 取内置工具。

无需重新解析影片；重新点「列出切点」即可。若自动切点仍失败，按页面提示直接「看起点」→拖动/上一帧/下一帧→「取当前为端点」→「添加」。

## 验证记录

- `go build ./...`、`go vet ./...`、`node --check static/js/app.js` 通过。
- 单测：`TestMediaExecPath*`、`TestFFmpegMajorFromVersion`、`TestVideoFPSArgsByMajor`、`TestDetectShotCutsRealBoundaries`、真实模板学习/跨位置留出测试通过。新的切点测试阈值/候选数按样本验证，返回边界仍包含 `3.92 / 10.68 / 4.00`。
- **Windows 一键包（zip 解压副本，PATH 清空，内置 tools/）**：
  - 版本 `1.3.3-rc.2-range.6`，登录/解析 200；
  - `/api/test/cuts` 200 → `[0, 3.92, 4.36, 4.8, 10.68, 10.92, 11.96, 12.36, 13.103]`；
  - `/api/clean` 200。
- **Edge UI 全链路**：正常切点快捷区间选择 `3.920–13.103`、`看起点` 到 3.92 s 暂停；模拟 `/api/test/cuts` 500 时出现手选提示，`看起点` 加载原始段、设 `currentTime=10.68`、点「取当前为终点」→ 止秒 `10.680`；整段标记清除、4 段裁剪、单段 4 s、整片播放结束 24.44 s 全部通过，0 条 console/page error。
- zip/tar 结构、权限（Linux 主程序/tools/start.sh 755）与包内 SHA-256 清单校验通过。
- 说明：Linux 主程序与 Linux 工具二进制无法在当前 Windows 主机直接执行，做了 ELF64 x86-64/静态/权限/哈希与功能字符串校验；Windows 包做了实际运行验证。若 Linux 包仍报错，请把界面完整错误和 `./tools/ffmpeg -version` 输出发我。
