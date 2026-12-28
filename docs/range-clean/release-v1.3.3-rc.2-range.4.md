# v1.3.3-rc.2-range.4 一键部署测试包（内置 ffmpeg）

- 构建时间：2026-12-24 18:50（Asia/Shanghai）
- 源码基线：`abb084e`（v1.3.3-rc.2）+ 当前工作区 `range.3` 工具解析修复 + `range.4` 内置工具
- 用途：临时测试，不是正式发布。解压后启动，无需再安装 ffmpeg，无需改 PATH。
- 上一版 `range.3` 可以不用了。

## 产物与 SHA-256

| 平台 | 文件 | SHA-256 |
| --- | --- | --- |
| Linux amd64 zip | `output/releases/Boyqcb-v1.3.3-rc.2-range.4-linux-amd64.zip` | `c17e29e47ed85483b7fb5a548c884b9da08eae9c1236e57c02d188cdca42c8a7` |
| Linux amd64 tar.gz | `output/releases/Boyqcb-v1.3.3-rc.2-range.4-linux-amd64.tar.gz` | `0b253705df3913a1e4ee422e640718ba5c99e840c32c0d15c4eb7beb82e6f217` |
| Windows x64 zip | `output/releases/Boyqcb-v1.3.3-rc.2-range.4-windows-amd64.zip` | `98abe8f7d84cdd2ae5e787e5249ca4de8be67e731ec698d5b8254c68eebdf99e` |

解压后的顶层目录分别为 `Boyqcb-v1.3.3-rc.2-range.4-linux-amd64/`、`Boyqcb-v1.3.3-rc.2-range.4-windows-amd64/`。包内含 `SHA256SUMS.txt`（列出包内主程序、工具、说明等所有文件的 SHA-256）。

## 包里多带了什么

- Linux：
  - `Boyqcb`（Linux x86-64 主程序）
  - `tools/ffmpeg`、`tools/ffprobe`（**7.0.2 static x86-64**）
  - `tools/GPLv3.txt`、`tools/ffmpeg-readme.txt`、`tools/FFMPEG-NOTICE.txt`
  - `start.sh`、`data/.htaccess`、`测试说明.md`、`SHA256SUMS.txt`
- Windows：
  - `Boyqcb-v1.3.3-rc.2-range.4-windows-amd64.exe`
  - `tools/ffmpeg.exe`、`tools/ffprobe.exe`
  - `tools/GPLv3.txt`、`tools/FFMPEG-NOTICE.txt`
  - `start.bat`、`data/.htaccess`、`测试说明.md`、`SHA256SUMS.txt`

Windows 包约 58 MB，Linux zip/tar.gz 约 66 MB；不携带任何站点规则、标记、缓存或日志。

## 一键启动/部署

### Linux（宝塔 / systemd 服务器）

- 独立解压试跑：

  ```bash
  ./start.sh                 # 默认监听 :8091
  ADDR=127.0.0.1:18098 ./start.sh   # 已有实例占 8091 时换端口试
  ```

  `start.sh` 会先给 `Boyqcb`、`tools/ffmpeg`、`tools/ffprobe` 补执行权限，不依赖服务进程 PATH。
- 覆盖升级已有实例（例如 `/www/wwwroot/boyqcb`）：
  1. 停止旧项目；
  2. 保留 `data/`；
  3. 用本包的 `Boyqcb` 覆盖旧主程序，把 `tools/` 整个复制到主程序同级目录；
  4. 启动旧项目即可（启动命令不变）。不需要重新解析；直接点「列出切点」验证。

### Windows

- 双击 `start.bat`（默认监听 `:8091`）；或 `start.bat 127.0.0.1:18098` 换端口。
- 直接运行 exe 也可以：程序会自动从同级 `tools\` 找 ffmpeg/ffprobe。

## 为什么现在不依赖 PATH/手动安装

程序查找顺序：`QCB_FFMPEG`/`QCB_FFPROBE` → exe 同目录及其 `bin/`、`tools/`、`tools/ffmpeg/bin/`、`tools/ffmpeg/` → 进程 PATH → 常见系统路径。本包把工具放在 `tools/`，所以直接用第 2 步命中。
如果系统里另有 ffmpeg，也可通过环境变量强制指定；找不到时界面会给出带路径的明确提示。

## 已验证

- **Windows 包内 exe + 包内 `tools/`，启动时 `PATH` 清空**：`/admin/api/me` 返回 `1.3.3-rc.2-range.4`，登录 200；对真实 film6 夹具解析 200；`/admin/api/test/cuts` 返回 `code=200` 与 `[0, 3.92, 4.64, 4.72, 4.8, 10.64, 11.08, 11.96, 12.04, 13.103]`；`/api/clean` 返回 200。这证明即使服务 PATH 为空，包内 ffmpeg 也生效。
- Linux zip/tar.gz 内 `Boyqcb`、`tools/ffmpeg`、`tools/ffprobe` 均为 **ELF64 x86-64**；zip 内 `Boyqcb`/`ffmpeg`/`ffprobe`/`start.sh` 权限为 755，tar.gz 同；数据/说明为 644。目录仅含主程序、tools、data、说明和校验文件。
- 本工作区 `go build ./...`、`go vet ./...`、定向单测通过；真实切点测试仍输出 `seg-150 → 3.92`、`seg-151 → 10.68`、`seg-450 → 4.00`。
- 说明：Linux 二进制无法在当前 Windows 主机上直接执行验证，因此只对包内 Linux 文件做了 ELF 架构/权限/内容校验；Windows 包做了真实启动与接口验证。Linux 运行时逻辑与 Windows 共用同一源码和工具解析代码。

## 已知限制

- Linux 静态 ffmpeg 来源：johnvansickle.com（ffmpeg 7.0.2 static amd64），许可证 GPLv3，说明在 `tools/`；Windows 包内为本地已有的 2018 ffmpeg + 2023 gyan ffprobe，亦含 GPLv3 文本。
- 包内 ffmpeg/ffprobe 较大（解压后约 160 MB），这是嵌入工具后的正常体积。
- 切点检测只是辅助定位，快切/渐变素材可能漏；请用「看起点/看终点」核对。
- 模板只匹配同一创意素材；换广告剪辑/素材要另学一个模板；单段内部“中间广告”当前保守整段丢弃。
- 首次播放到裁剪段需现算约 1–1.5 秒/段，之后缓存毫秒级。
- 未签名临时构建。
