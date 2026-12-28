# v1.3.3-rc.2-range.7 一键部署测试包（自动验活 + 官方 ffmpeg 一键安装 + 浏览器学习）

- 构建时间：2026-12-24 21:55（Asia/Shanghai）
- 源码基线：`abb084e` + 当前工作区 range.3–7 修复
- 针对用户实测：`range.6` 报 `ffmpeg 解码失败: ffprobe 不可用或输入异常: signal: segmentation fault`（内置静态 ffprobe 也会崩）。

## 产物与 SHA-256

| 平台 | 文件 | SHA-256 |
| --- | --- | --- |
| Linux amd64 zip | `output/releases/Boyqcb-v1.3.3-rc.2-range.7-linux-amd64.zip` | `a198c411d7be2b7b34100147fb59f3a0e111b542036ebfa1337a89f7bc1dd8ce` |
| Linux amd64 tar.gz | `output/releases/Boyqcb-v1.3.3-rc.2-range.7-linux-amd64.tar.gz` | `dcc805cd7d033693b872d349e54bb965e3021d75c3b0dc440cbee5a4c1e9edeb` |
| Windows x64 zip | `output/releases/Boyqcb-v1.3.3-rc.2-range.7-windows-amd64.zip` | `c51ad48193db351f1573a89babb1d0c8fe28606152d7f85095c6a20d5bf89118` |

包内含 `SHA256SUMS.txt`；Linux 包另含 `install-ffmpeg.sh`、`diag.sh`、`start.sh`；不含站点规则/标记/缓存/日志。

## 本版针对“静态工具持续 SIGSEGV”的三层修复

1. **候选工具逐个真跑 `-version` 验活，自动跳过崩溃二进制**
   - 顺序：`QCB_FFMPEG/QCB_FFPROBE` → PATH → 程序目录及 `tools/` → 常见系统路径。
   - 每个候选都执行 `-version`（8 s 超时）并验证版本横幅，SIGSEGV/超时的直接跳过，继续找下一个。
   - 全部失败时错误信息逐条列出每个候选的退出码/原因，不再笼统一句 not found。
   - 兼容 2018 的 `ffmpeg version N-92722-...` 横幅（无数字主版本，按旧版 `-vsync 0` 处理）。
2. **一键安装脚本 `install-ffmpeg.sh`（Linux）**
   - 自动 `apt-get update && apt-get install -y ffmpeg`（Debian 官方动态链接构建，适配本机 glibc/CPU），逐项验证 `ffmpeg -version`、`ffprobe -version`；
   - 配合上面的自动验活：装好后即使 `tools/` 里的静态二进制仍崩，Boyqcb 也会自动落到 `/usr/bin/ffmpeg`；也可设置 `QCB_FFMPEG=/usr/bin/ffmpeg`、`QCB_FFPROBE=/usr/bin/ffprobe` 强制指定。
3. **浏览器模板学习兜底（服务端 ffmpeg 不可用时自动启用）**
   - `/api/learn/suggest` 新增可选字段 `browser_templates`；
   - 服务端 ffmpeg/ffprobe 不可用时，前端自动用 `<video>` + canvas 从原始段画面采样（32×18 灰度、每 0.4 s 一个点），生成视觉模板并 POST 回服务端学习写回规则，**学习阶段不再需要服务端 ffmpeg**；
   - 保留 `range.6` 的帧差切点（不用 `select(scene)/showinfo`）与浏览器逐帧手选（「取当前为起点/终点」「上一帧/下一帧」）。
   - 说明：最终裁剪重编码仍需要一个可工作的 ffmpeg；因此仍建议先执行 `install-ffmpeg.sh`。

`diag.sh` 可在服务器上直接打印系统/CPU/内核信息、所有候选 `-version` 的退出码与 stderr，必要时贴输出即可定位。

## 升级步骤（保留 data）

1. 停止旧 Go 服务；
2. 保留 `data/`；
3. 用 range.7 的 `Boyqcb` 覆盖旧主程序，覆盖 `tools/`（可选，如果已计划改用系统 ffmpeg 也可把 `tools/` 改名让程序直接落到 `/usr/bin`），把 `install-ffmpeg.sh`、`diag.sh` 复制到程序目录；
4. 运行 `chmod +x install-ffmpeg.sh diag.sh && ./install-ffmpeg.sh`（若你希望自动装 Debian 官方 ffmpeg）；
5. 重启服务，确认版本号 `v1.3.3-rc.2-range.7`，再点「列出切点」。

## 已验证

- `go build ./...`、`go vet ./...`、`node --check static/js/app.js` 通过。
- 新增单测 `TestMediaExecPathSkipsCrashingBinary`：显式指定的崩溃二进制被拒绝、可用的被选中；版本横幅识别、fps 参数分支、真实切点测试均通过。
- **Windows 一键包（zip 解压副本、PATH 清空、内置 `tools/`）**：版本 `1.3.3-rc.2-range.7`、登录 200、解析 200、`/api/test/cuts` 200 → `[0, 3.92, 4.36, 4.8, 10.68, 10.92, 11.96, 12.36, 13.103]`、`/api/clean` 200。
- **模拟服务端 ffmpeg 崩溃（QCB_FFMPEG/QCB_FFPROBE 指向 exit 139 脚本）的 Edge UI 测试**：
  - 手动填 `3,3.92,13.08` 与 `4,0,10.68`，点「规则学习建议」；
  - 前端自动用浏览器画面采样生成模板（**19.84 s / 496 帧 / 50 个特征点**），二次请求 `/api/learn/suggest` 携带 `browser_templates` 成功返回 1 个模板；
  - 0 条 console/page error；截图 `docs/range-clean/evidence/ui-browser-tpl.png`。
- 包内 SHA-256 清单、zip/tar 权限校验通过；Linux 二进制与内置 Linux 工具仍为 ELF64 x86-64，无法在 Windows 主机直接执行。

## 留给你决定的偏好

- 若系统 ffmpeg 装好后仍想保留极简包体，可把 `tools/` 移除，完全依赖 Debian 官方 ffmpeg（推荐，体积最小且最稳）；
- 若不能安装系统 ffmpeg（无 root/无外网 apt），需要我另做纯浏览器端转码上传的原型，属于后续产品取舍。
