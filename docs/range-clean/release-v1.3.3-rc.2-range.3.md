# v1.3.3-rc.2-range.3 临时测试版（修复服务器找不到 ffmpeg）

- 构建时间：2026-12-24 17:33（Asia/Shanghai）
- 源码基线：`abb084e`（v1.3.3-rc.2，含段内净化与切点选择式）+ 当前工作区修复
- 用途：临时测试，不是正式发布；解压到独立目录运行
- 修复目标：界面报 `ffmpeg 切点分析失败: exec: "ffmpeg": executable file not found in $PATH`

## 产物与校验

| 平台 | 文件 | SHA-256 |
| --- | --- | --- |
| Windows x64 zip | `output/releases/Boyqcb-v1.3.3-rc.2-range.3-windows-amd64.zip` | `762dbe834536da673c36332ec659c189ad2e9d7e524bfebd94b2994ff65ff8f1` |
| Linux amd64 zip | `output/releases/Boyqcb-v1.3.3-rc.2-range.3-linux-amd64.zip` | `a4be6f8488b49f57431ce89a0056d86b6153ff4bba8657fb500b56d1f4a46939` |
| Linux amd64 tar.gz | `output/releases/Boyqcb-v1.3.3-rc.2-range.3-linux-amd64.tar.gz` | `d4d72cc09b5856610c70914af37a038cb808987425f8149559d48d6909fd7229` |

包内（Windows zip 根目录为 `Boyqcb-v1.3.3-rc.2-range.3-windows-amd64/`）：

- Windows：`Boyqcb-v1.3.3-rc.2-range.3-windows-amd64.exe`
- Linux：`Boyqcb`
- `data/.htaccess`、`测试说明.md`、`SHA256SUMS.txt`
- 不携带任何站点规则、标记、缓存或日志。

exe 校验：

- Windows exe：`8a8f66874a5bc207a5d63f6993d24fad79d61cc3cc275bab8fa565bc6bfd5f69`
- Linux 可执行文件：`abb91d1534bdfd02b8b10b84de8d871111be4d980a4efcf107521996168d2b27`

## 本版修复内容

`ffmpeg`/`ffprobe` 的查找不再只依赖服务进程的 `PATH`：

1. `QCB_FFMPEG` / `QCB_FFPROBE`（以及 `FFMPEG_PATH` / `FFPROBE_PATH`）显式路径；
2. 程序同目录及 `bin/`、`tools/`、`ffmpeg/bin/`、`ffmpeg/` 子目录；
3. 进程 PATH；
4. 常见安装绝对路径：Linux `/usr/bin`、`/usr/local/bin`、`/bin`、`/snap/bin`、`/opt/ffmpeg/bin`、`/usr/lib/jellyfin-ffmpeg` 等；Windows `C:\ffmpeg\bin`、`Program Files\ffmpeg\bin` 等。

找不到时界面会直接显示“未找到 ffmpeg（已搜索 …）”并提示安装/配置方式，不再只是一句 `not found`。
切点接口在抓取整段 TS 前先检查工具可用性，缺工具时立刻返回明确错误。
（`range.2` 的切点选择式、整段标记清理确认、单段裁剪播放修复均保留。）

## 升级/使用

- **Linux 服务器（宝塔 Go 项目等）**：用本包 `Boyqcb` 替换旧程序（保留原 `data/`），重启即可；新程序为 ELF x86-64。若旧程序装了 `data/`，无需重建站点规则。给执行权限 `chmod +x Boyqcb`。
- **Windows**：用新 exe 替换或独立解压运行。
- 服务器尚未安装 ffmpeg：

  ```bash
  # Ubuntu / Debian
  sudo apt-get update && sudo apt-get install -y ffmpeg
  # CentOS / Rocky / Alma
  sudo yum install -y ffmpeg
  ```

- 若 ffmpeg 已在非标准路径：

  ```bash
  export QCB_FFMPEG=/绝对路径/ffmpeg
  export QCB_FFPROBE=/绝对路径/ffprobe
  ```

  或把 `ffmpeg`/`ffprobe` 放到 `Boyqcb` 同目录；Windows 放 `ffmpeg.exe`/`ffprobe.exe` 到 exe 同目录。
  systemd 可写 `Environment=QCB_FFMPEG=/usr/bin/ffmpeg`、`Environment=QCB_FFPROBE=/usr/bin/ffprobe`。

## 已验证

- `go build ./...`、`go vet ./...`、`cgo=0 GOOS=linux GOARCH=amd64 go build` 均通过。
- 新单测：`TestMediaExecPathEnvOverride`、`TestMediaExecPathMissingHasActionableMessage` 通过；真实切点测试仍返回 `seg-150 → 3.92`、`seg-151 → 10.68`、`seg-450 → 4.00`。
- **PATH 为空的实测**：把 `ffmpeg.exe`/`ffprobe.exe` 放到 exe 同目录、启动服务时清空 `PATH`；`/admin/api/test/cuts` 仍返回 `code=200` 和 `[0, 3.92, 4.64, …, 13.103]`，证明不再依赖服务 PATH。
- 发布包结构复核：Windows zip 和 Linux zip 解压后仅含主程序、`data/.htaccess`、说明与校验文件；Linux 文件头为 ELF `7f 45 4c 46`。Windows 包内 exe 输出 `v1.3.3-rc.2-range.3`。
- 发布用 Linux/Windows 二进制均不含第三方依赖。

## 提醒

- 这只是修复 `ffmpeg` 查找问题；段内标记/学习/切点选择式的用法见 `测试说明.md`。
- 切点仍是辅助定位，广告 ↔ 正片硬切通常会列出，快切/渐变可能漏。
- 临时构建，测试完可删除目录回退。
