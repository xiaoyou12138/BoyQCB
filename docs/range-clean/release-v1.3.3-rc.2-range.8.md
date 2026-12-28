# v1.3.3-rc.2-range.8（宝塔无需执行 .sh：后台一键修复 ffmpeg）

- 构建时间：2026-12-24 22:20（Asia/Shanghai）
- 用途：临时测试，不是正式发布
- 针对：宝塔文件管理器不能执行 `.sh` 脚本，用户不想手动敲命令装 ffmpeg。

## 产物与 SHA-256

| 平台 | 文件 | SHA-256 |
| --- | --- | --- |
| Linux amd64 zip | `output/releases/Boyqcb-v1.3.3-rc.2-range.8-linux-amd64.zip` | `41d4a591a98f2eb4730cd4dc753bfd5a89b369309b370fd006b7e33831c071e2` |
| Linux amd64 tar.gz | `output/releases/Boyqcb-v1.3.3-rc.2-range.8-linux-amd64.tar.gz` | `fa3825dba8e192fb2847d6bc79147ce22d9b05db74edc5306917f37ceb0d479a` |
| Windows x64 zip | `output/releases/Boyqcb-v1.3.3-rc.2-range.8-windows-amd64.zip` | `8a9566bf6747fd2fc3b09a8e2b7ac50e5eda2a9fcf19a99289433acf0b4135ae` |

## 现在怎么操作（宝塔）

1. 停旧 Go 项目 → 保留 `data/` → 用本包 `Boyqcb` 覆盖旧主程序 → 重启（不用执行任何 `.sh`）；
2. 打开 M3U8 测试页 → 在「段内时间区间」工具条点 **「一键修复 ffmpeg」**（或点「列出切点」失败后结果区也有同一个按钮）；
3. 后台自动执行 `apt-get update -y && apt-get install -y ffmpeg` 安装 Debian 官方 ffmpeg 并验活，成功后自动重新列出切点。

按钮调用 `POST /admin/api/system/install-ffmpeg`（需登录、仅 Linux、不接受任何外部参数），失败时返回完整命令输出。安装后自动清空工具缓存，下一次调用落到 `/usr/bin/ffmpeg`，跳过会 SIGSEGV 的内置静态工具。

前提：Boyqcb 进程有包管理器权限（宝塔 Go 项目通常以 root 运行）。如果 apt 受限，按钮会给出明确错误；也可在宝塔「终端」粘贴一行 `apt-get update -y && apt-get install -y ffmpeg`。

保留 range.7 的全部能力：候选工具逐个 `-version` 验活自动跳过崩溃二进制、浏览器模板学习兜底、帧差切点、浏览器逐帧手选。

## 已验证

- `go build ./...`、`go vet ./...`、`node --check static/js/app.js` 通过。
- Windows 包（PATH 清空、内置 `tools/`）：`v1.3.3-rc.2-range.8`、登录 200、切点 200、`/api/clean` 200；
- 模拟崩溃工具 + 调用一键安装接口：Windows 下正确返回“仅 Linux 支持一键安装”并附完整提示，不执行任何外部命令；
- Linux 安装逻辑为 `sh -c` 固定脚本（仅 apt/yum/apk），安装前后验活，代码路径已静态检查；Linux 二进制无法在本机 Windows 执行。

## 提醒

- 若按钮安装后仍报 `signal: segmentation fault`，点「看起点」+「上一帧/下一帧」+「取当前为起点/终点」手选，模板学习仍可由浏览器画面采样完成；并把后台返回的输出发我。
- 系统装的 Debian ffmpeg 是动态链接版本，与本机 glibc/CPU 匹配，通常比静态构建稳定得多。
