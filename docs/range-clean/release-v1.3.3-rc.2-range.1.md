# v1.3.3-rc.2-range.1 临时测试版

- 构建时间：2026-12-24 13:43（Asia/Shanghai）
- 源码基线：`f9074c7`（v1.3.3-rc.1）+ 当前未提交的段内净化改动
- 用途：给你本机试「段内广告区间标记 → 模板学习 → 精确净化」，不是正式发布
- 安装：解压到独立目录运行，不覆盖现有实例；测试完删除目录即可
- 数据：包内 `data/` 仅含 `.htaccess`，首次启动生成默认规则；不携带任何现有站点规则/标记/缓存

## 产物

| 文件 | 路径 |
| --- | --- |
| 压缩包 | `output/releases/Boyqcb-v1.3.3-rc.2-range.1-windows-amd64.zip` |
| 解压目录 | `output/releases/Boyqcb-v1.3.3-rc.2-range.1-windows-amd64/` |
| 使用说明 | 包内 `测试说明.md` |

校验值：

```text
692403146636a90ac2941453a702d88c4905fd59d2a6c004ef7a46dc45e5d98a  Boyqcb-v1.3.3-rc.2-range.1-windows-amd64.exe
072e696da8b7926ca1aea563bb94118ce1d56c18fca61065576f3e2054e7a9eb  Boyqcb-v1.3.3-rc.2-range.1-windows-amd64.zip
```

## 快速开始

```powershell
.\Boyqcb-v1.3.3-rc.2-range.1-windows-amd64.exe -addr 127.0.0.1:18098 -nobrowser
```

浏览器打开 `http://127.0.0.1:18098/admin/`，默认密码 `admin123`。首次需在「资源站规则」新增你的源站规则，再到「M3U8 测试」按包内说明标记段内区间并学习模板。

## 相对 v1.3.3-rc.1 的变化

- 标记模型：`marks.json` 新增 `ranges`（段号 + 段内起止秒），旧 `segs` 整段标记继续兼容；旧前端只发 `segs` 不会清空 `ranges`。
- 规则模型：站点新增 `ad_templates`，保存低分辨率视觉模板；`rules.json` 写回前仍自动备份。
- 解析：有模板的站点在短 `DISCONTINUITY` 块内做模板匹配，只裁广告区间；混合段不再整段删除。
- 净化：按帧裁剪 + 重编码（`libx264 veryfast CRF18 / AAC 160k`），归一化时间戳并补偿 AAC 编码器延迟；必要时补 `EXT-X-DISCONTINUITY`、更新 `EXTINF`。
- 缓存/播放：新增 `.plan.json` 计划 sidecar 与 `/api/clean/ts` Range 媒体端点；只改写裁剪段，未改段保留源站 URL；模板/规则变化会使净化缓存失效。
- 测试页：新增「段内时间区间」输入与行内展示、模板学习勾选；单段「播放」也按裁剪后时长返回。
- 修复验收中发现的单段预览问题：此前单段播放强制 `raw=1` 会播放未裁剪原段，现改为播放裁剪内容。

## 本版已验证

- `go build`、`go vet ./...`、`node --check` 通过。
- 定向回归 + 新增单测 25 项通过。
- 隔离实例真实 HTTP 全链路：模板学习 → 写回 → 重解析 4 段精确裁剪 → `/api/clean` 冷 2.16 s/缓存 0.009 s → 裁剪媒体冷 1.27 s/热 0.006 s → Range 206 → Edge 播放到 24.44 s 结束。
- 重启后净化列表与裁剪 TS 仍可用；旧标记载荷兼容；重叠/越界区间被拒绝。
- 发布包内 exe 直接接真实夹具复跑：`/api/clean` 200、2 条本地裁剪 URL、裁剪 TS 2,022,692 B / 98 帧、`Range` 206、`EXTINF:3.943220`。
- 详见 `docs/range-clean/report.md` 与同目录证据。

## 已知限制

- 模板只匹配同一创意素材；换剪辑版本需再标一个模板，不做语义识别。
- 一个段内部“中间广告”（前后都是正片）当前保守整段丢弃。
- 首次播放到裁剪段需现算约 1–1.5 s/段，之后走缓存。
- 段内功能依赖 PATH 中的 `ffmpeg` / `ffprobe`。
- 未签名临时构建，Windows SmartScreen 可能提示。

## 回退

停止进程并删除解压目录；现有 8091 实例与其 `data/` 完全不受影响。
