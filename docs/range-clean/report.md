# M3U8 段内广告净化实验与实现报告

版本基线：`v1.3.3-rc.1`（`f9074c7`）
目标样本：`segment.ts`（SHA-256 `3DE02ED96C70C2D6054D512EF06D22A4D0010B7FBB5D6C73035B680AC98716C1`）
数据目录：`docs/range-clean/evidence/`

## 1. 结论

**这次应实现的是“段内时间区间 + 视觉模板 + 按需裁剪重编码”，不是继续给整段加指纹。**

- 13.103 s 样本的真实正片/广告接缝在**视频时间轴 3.92 s**：正片是前 98 帧（原始 PTS 4.00 s 以前），广告从第 99 帧（原始 PTS 4.00 s）开始；`3.84 s` 会少保留 2 帧正片。
- 同片第二个混合块的接缝在 4.00 s，广告素材与第一个块相同（19.84 s / 496 帧），只是切进了不同的 HLS 分片位置。因此一个从段内标记学习的视觉模板，能直接覆盖同片的另一处广告。
- 13.103 s 段之后的 17.02 s 段并不是整段广告：它是“广告 0–10.68 s + 正片 10.68–16.92 s”。旧自动命中 `[150,152]` 和把第 151 段整段标为广告，都会多删正片；整段方案在语义上就不够用。
- 单纯 `ffmpeg -c copy` 虽然 0.06 s 完成、能通过解码，也能在 Edge 里播完，却保留了 1–2 帧广告并漏掉正片尾帧；**“解码成功 / Edge 能播”不能作为净化正确性的充分条件**。最终方案采用保留帧区间精确重编码（约 0.6–1.1 s/段），并补偿 AAC 编码延迟。
- 模板在真实同素材留出块上做到帧级精确：同片 A→B 的帧级精确率/召回率均为 **1.00**；第二部影片另一位置（块 901，594 帧）**P=R=1.00、边界零帧误差**。冷缓存全链路 `/api/clean` 实测 1.68–1.98 s、首段媒体首次生成 1.10–1.15 s，之后 5–8 ms 命中缓存；Edge 实际播放到 `ended=true`，无 HLS/网络错误。

### 已落地的最小实现

| 层面 | 实现 |
| --- | --- |
| 段内检测 | `ad_templates`：32×18 灰度、等比缩放居中补黑边、每 0.2 s 采样；只在 ≤120 s 的 `DISCONTINUITY` 块内匹配，平均灰度绝对差阈值 8/255 |
| 净化 | 保留前缀/后缀；`libx264 veryfast CRF18 + AAC 160k`；视频按帧裁剪、音频按时间裁剪并补偿 1024 采样编码器延迟；时间戳归零；每个裁剪段后必要时补 `EXT-X-DISCONTINUITY`，更新 `#EXTINF` |
| 缓存/播放 | `.plan.json` sidecar + 缓存 m3u8；`/api/clean/ts` 按需生成并 `http.ServeContent` 支持 Range；未修改的段保留源 URL，测试页预览仍全部走本地 token 代理 |
| 标记/学习 | `marks.json` 增加 `ranges`（`index/dur/start/end/url/kind/was_ad`）；测试页增加“段内时间区间”输入、行内展示和模板选择；`/api/learn/suggest` 返回候选模板，`/api/learn/apply` 写入并备份 `rules.json` |
| 选择式定界 | 测试页「列出切点」调用 `GET /api/test/cuts?token=&i=`（管理员鉴权），ffmpeg 场景切换检测结果按 token+段号缓存；列出候选起/止秒和快捷区间，点选填入；「看起点/看终点」用原始 TS 定位并暂停核对画面 |
| 失效/回退 | 有模板的站点用“链接 + 规则/模板摘要 + 版本”的缓存键；短块抓取/解码失败保守整块丢弃；裁剪 TS 生成失败返回 502，不回退原始段 |

主要入口：`internal/core/range_detect.go`、`range_media.go`、`range_render.go`、`range_types.go`；接口与 UI：`internal/web/marks.go`、`internal/web/preview.go`、`internal/web/range_media.go`、`static/js/app.js`。完整回归说明见第 6 节。

## 2. 原始 TS 复核

### 2.1 样本来源与两个分片

现场 8091 实例的 `xgplay17` 片源媒体列表里：

- 第 150 段：`#EXT-X-DISCONTINUITY`，`#EXTINF:13.103`，其 URL 下载得到的 7,836,216 B 文件与目标 `segment.ts` 的 SHA-256 完全一致。
- 第 151 段：`#EXTINF:17.020`，不重新出现 `DISCONTINUITY`，原始 PTS 接着第 150 段继续。
- 第 152 段前才重新出现 `DISCONTINUITY`。所以第 150、151 是同一个广告插播块的两片，不是三个整段广告。

> 现场页面里的人工标记实际落在第 151 段（旧命中为 `[150,152]`）；仓库静态 `marks.json` 中另一个 index=150 的记录属于旧 `wsyzym` 影片。两者不是同一件事。本报告用“第 150 段”指真实 13.103 s 混合段，用“第 151 段”指后一片 17.020 s 混合段。

### 2.2 容器、PES、NAL 与时间线

`ffprobe`：MPEG-TS 1 个 program、2 条流；format duration **13.103222 s**，format start 0.056778 s；video h264 High 1920×960、25 fps、start 0.08、duration 13.08；audio AAC LC 44100 Hz stereo、start 0.056778、duration 13.026389。

自写 TS 解析器（`audit_ts.py`，结果全文在证据 `raw-ts-pes-nal-audit.txt`）：

- 188 B 包同步正常；视频 PID `0x100` 共 **327 个 PES**，音频 PID `0x101` 共 561 个 PES；视频 DTS 增量在 270 处为 0.04 s，另有 28 个 PES 未携带 DTS（由 ffmpeg 推断），不是 PTS 回退。
- 视频帧的 NAL 类型：除第 0 个 PES 为 `[AUD(9), SPS(7), PPS(8), SEI(6), IDR(5)]` 外，全部是 `[AUD(9), non-IDR slice(1)]`。**唯一 IDR/SPS/PPS 在整段开头（PTS 0.08）**，3.92/4.00 s 接缝处没有 IDR、SPS/PPS 或 PES 时间戳重置。
- 全段 `ffmpeg -i segment.ts -map 0:v:0 -map 0:a:0 -f null NUL` 退出 0；视频 327 帧成功解码、0 个解码错误；`ffprobe` 也成功读出 327 帧视频、561 个音频包。ffmpeg 调试日志里的 `cur_dts is invalid` 只在起始流初始化阶段出现，并非接缝损坏。

### 2.3 精确边界（已用逐帧截图人工复核）

用 `-copyts` 复原原始 PTS，再用 `showinfo` 逐帧输出；截图（证据 `film1-boundary-3.88-3.92.png`）来自 ffmpeg 默认输出时间，**标签值比原始 PTS 小 0.08 s（视频首帧 PTS）**：

| 视频时间（首帧=0） | 原始视频 PTS | 内容 | 帧数（25 fps） |
| --- | --- | --- | --- |
| 0.00–3.92 s | 0.08–4.00 s（末帧 3.96） | 第 150 段里的正片 | **98 帧** |
| 3.92–13.08 s | 4.00–13.16 s | 广告（第 150 段尾部） | 229 帧 |
| 第 151 段 0–10.68 s | 13.16–23.84 s | 同一广告续放 | 267 帧 |
| 第 151 段 10.68–16.92 s | 23.84–30.08 s | 正片恢复 | 156 帧 |

即：**广告实际为 19.84 s / 496 帧，横跨“第 150 段尾 9.16 s + 第 151 段头 10.68 s”**；第 151 段后面还有 6.24 s 正片。

同片另一个块复核结果：第 450 段正片保留 **前 4.00 s（100 帧）**，广告从 4.00 s 到段尾并接到第 451 段前 9.80 s；第 451 段保留后 4.00 s。两个块用同一 19.84 s 商业素材（重编码后的压缩字节不同，但视觉序列一致）。

### 2.4 为什么此前 3.84 s 的“裁切”看似能播

现场遗留的 `reencode-clean-3.84s.ts` 视频时长为 3.84 s，即 96 帧，**少保留第 97、98 帧正片（80 ms）**。原因是把 ffmpeg 默认输出时间当成了原始 PTS，未加回视频首帧的 0.08 s。该文件仍可解码、仍可播放，但边界不正确。

另外，`-c copy -t 3.84` 输出 98 帧，其中 97 帧对应原片正片、1 帧对应广告帧；`-c copy -t 3.92` 输出 100 帧，其中含 2 帧广告。两者 `ffmpeg` 解码退出码均为 0，Edge 也能播完——这证明“能播”无法发现裁剪错误。

## 3. 现有整段方案为什么失效

对照源码核对到的事实：

1. **数据模型没有段内秒/帧轴**：`Segment` 只有 `Idx/Dur/Name/Disc`；`hits` 是 `[][2]int` 的 1-based 整段闭区间（`internal/core/types.go`、`parse.go`、`filter.go`）。`BuildClean` 删的是整段的所有行，`preview` 的 `SegmentView.Ad` 也只能是整段布尔值。
2. **所有主检测判据的输入都是整段**：`sequence` 按整段 URI 路径/序号；`blockcut/shortblock/slicebatch/discpair` 按整段时长或 DISC 块；短列表还会提前返回。单条 13.1 s 混合 TS 永远无法被这些判据拆开。
3. **整段指纹/哈希的粒度与采样位置不对**：对第 150 段做“广告漏判”标记，会把整段 `13.1 s` 当广告，或把包含正片的整段开头作为哈希样本；既不能定位到 3.92 s 接缝，也会把同段正片一起删。若把第 151 段整段标为广告，则会删掉它后面的 6.24 s 正片。
4. **保护指纹只能保护整段**：`keep_fingerprints` 命中的是一个整段命中块，无法表达“同一段 3.92 s 前保留、之后删除”。
5. **缓存会在学习后继续返回旧结果**：旧缓存键只是 `MD5(link)`，学习只 `reload` parser，不改变缓存 URL。
6. **现场配置处于“主判据指纹为空”的状态**：`xgplay17` 规则 `detect_mode=fingerprint`、`fingerprints=[]`，旧整段命中又被清掉；隔离夹具复现了“无模板时 12 段返回 0 命中”，这就是当前漏判的直接表现。

## 4. 选项实验与推荐

### 4.1 段内定界方法

| 方案 | 证据 | 结论 |
| --- | --- | --- |
| 继续整段检测 / 时长指纹 | 基线 0 命中；整段命中只能删整段 | 放弃 |
| 只看整段首/尾 DISCONTINUITY 或 EXTINF | 第 150 段从 13.103 被切在正片之后；第 151 段是广告+正片混合；离散点不止一个 | 不可行 |
| 纯场景切换（ffmpeg `select=gt(scene,0.30)`） | 样本在 3.92 s 有 0.81 的切点，但广告内部 10.64 s 等也有 0.67 的切点，片尾还有正片切点；不同素材/画幅切点数量变化大 | 只能作为辅证，不单独用于定界 |
| **低分辨率视觉模板 + 帧级匹配** | 见下 | **采用** |

模板规格：32×18 灰度，等比缩放后居中补黑，不拉伸画幅；每 5 帧（25 fps 下 0.2 s）取一个特征点；保存 100 个缩略帧，不保存原画、URL 或字幕。候选按模板时间点映射到自身 fps（可处理 25 fps 与 29.97 fps）。

实测分数（平均灰度绝对差，阈值 8/255）：

- 电影 1：模板在源块自身得分 **0.00**；在同片另一位置（块 450/451，25 fps）得分 **0.07**，非相邻最佳位置最低 8.08；纯正片负控制序列最佳 58.01，未命中。阈值与次优之间有 >7 倍间隔，未出现边界误差。
- 电影 1 模板在多处电影 2 块（29.97 fps、同广告活动但不同剪辑版本）上**不命中**，没有误删；这正说明模板匹配的是“同一创意素材”，不是广告语义分类器。
- 因此电影 2 的留出评测使用电影 2 块 450 学习、块 901 留出：模板 594 帧、29.97 fps；块 901 的 794 帧中精确定位 `[100,694)` → 三个段区间 `901[3.337,10.177)`、`902[0,6.306)`、`903[0,6.673)`。与逐帧真值完全一致。

**精确率/召回率（帧级，半开区间）**

| 留出样本 | 模板训练来源 | 真值广告帧 | 预测 | TP / FP / FN | P / R |
| --- | --- | --- | --- | --- | --- |
| 电影 1 块 450/451 | 电影 1 块 150/151（A→B） | 496 | 496 | 496 / 0 / 0 | **1.00 / 1.00** |
| 电影 2 块 901–903 | 电影 2 同素材块 450–452（不同影片位置） | 594 | 594 | 594 / 0 / 0 | **1.00 / 1.00** |
| 电影 2 不同创意变体块 | 电影 1 模板 | 是广告但素材不同 | 0 | 0 / 0 / 全部 | 0 / 0（**不命中，不误删**） |

候选块层面：电影 1 的 12 段隔离夹具中，短 DISC 块共 5 个，其中 2 个是真广告块；模板预测 2 个且全部正确（P=1.00，R=1.00），其余 3 个普通块不命中。
结论：**同一素材（跨 HLS 分片位置、同片另一处、不同影片另一位置）可复用；不同创意/剪辑变体必须分别标记学习**。这是可复用性的边界，不应通过放宽阈值硬匹配变体。

### 4.2 尾部裁剪与重编码

| 变体 | 耗时 | 输出/校验 | 结论 |
| --- | --- | --- | --- |
| `-c copy -t 3.84` | 0.06 s | 98 视频帧，其中 1 帧为广告，漏 1 帧正片；`decode_exit=0` | 快但错误 |
| `-c copy -t 3.92` | 0.06 s | 100 帧，其中 2 帧广告；Edge 能播完 | 快但错误，拒绝 |
| `-c copy` + 只重编音频 | 0.11 s | 仍 100 帧、2 帧广告 | 拒绝 |
| 简单 `-c:v libx264 -t 3.943`（未按帧） | 0.6 s | 95–98 帧随 `-t` 取整浮动，易少帧/多音 | 不采用 |
| **视频 `trim=start_frame:end_frame` + 音频 `atrim` + `-muxdelay 0 -muxpreload 0`** | **0.55–0.65 s/段**（端到端含抓取 1.10 s） | 98 帧，全部对应原片 0..97，0 帧广告；输出 3.943222 s，视频 3.92 s/98 帧，音频与源时间线对齐 0 采样偏差 | **采用** |

音频细节：20 ms 级 AAC 帧决定接缝可精确到一个 AAC 帧边界；重编码测试先用 `atempo` 不适用。最终命令在归一化时间线上先 `atrim` 再补回 AAC 编码器 1024 采样（23.22 ms）前置延迟，得到与原始 A/V 时间线一致的输出；最终前缀输出音频结束于 PTS 3.981 s < 接缝 4.00 s，没有带入广告音频。

最终每段生成 TS 的特征：首帧起为 IDR/关键帧，PTS 从接近 0 的 0.08 s（视频）/0.056778 s（音频）开始；随后 m3u8 在后续段前补 `EXT-X-DISCONTINUITY`，Edge/hls.js 已实际播放验证。

### 4.3 净化 TS 的缓存、播放代理与 M3U8 改写

推荐并已实现的模式：**lazy 生成 + sidecar 计划 + 仅改写裁剪段**。

- `/api/clean` 冷解析（清空缓存、已写入模板）：**1.678 s**（复核轮 1.982 s）；同一 URL 再请求 **0.008 s**（复核轮 0.008 s；缓存命中，`Time` 由 1.67 s → 0.00 s）。
- `/api/clean/ts` 首次请求（真正冷）：**1.099 s**（复核轮 1.154 s；抓源 7.84 MB + 重编码）→ 2,022,692 B、98 帧；再取 **0.0054 s**（复核轮 0.006 s）；`Range: bytes=0-188` 返回 **206** 和 `Content-Range: bytes 0-188/2022692`。
- 测试页预览 `/api/test/ts` 首次裁剪生成 1.14–1.50 s（含路径/缓存初始化），后续 11–29 ms；原始段 `raw=1` 7,836,216 B、327 帧保持不变。
- M3U8 改写（film6，2 个裁剪段）：共 6 段输入，输出 577 B，**2 条本地 `/api/clean/ts` + 4 条源站 URL**；裁剪段 `EXTINF` 由 `13.103/17.020` 改为 `3.943220/6.263220`，`#EXT-X-DISCONTINUITY` 3 条（入口 1 + 裁剪段之间新增 1 + 原出口 1）。测试页预览列表是 12 段、12 条本地代理（测试页原本就全代理，避免源站 Referer/CORS 问题）。
- **Edge 实测**：`/api/clean` 输出（远端 + 本地混合）在 Edge 156 / HLS.js 1.7.1 中从 0 播放到 **24.44 s 结束**，`videoWidth=1920,height=960`，无致命 HLS 事件、无 HTTP 失败；截图 `edge-public-clean-ended.png`。测试页同一清理播放路径（预览 token 代理）也在 Edge 中到 24.44 s `ended=true`，无 console/page error；截图 `ui-edge-clean-playback.png`。

为什么不用 eager 在 `/api/clean` 里同步转码：实测每个裁剪段首次生成 1.10 s；film6 有 2 个裁剪段，eager 会把解析接口冷延迟从 1.68 s 增到约 2.8 s 以上（未并行化时），而 lazy 只在真正播放到该段时付一次 1.10 s，且不同客户端共享缓存。
为什么只改写裁剪段：实测仅裁剪段的本地代理就能让 Edge 完整播完，未修改段保留源 URL，避免把整片带宽都搬过本服务；源站限制 Referer/CORS 时，测试页仍全代理，已验证可用。
为什么缓存放 sidecar + 片段级哈希：`cache/<站点>/<key>.m3u8` 旁写 `<key>.plan.json`，裁剪文件放 `cache/<站点>/trims/<hash>.ts`；分享缓存计划重启后仍能播放；同一裁剪哈希跨测试页/公开接口复用。模板/规则变化时 `CacheKeyForSite` 改变主缓存键；无模板站点继续用旧 URL MD5 键，兼容旧缓存和旧接口。

### 4.4 失败回退

用真实下载失败单测验证了保守策略：有模板时，若短块抓取/解码失败，`detectRangeAds` 把所有相关段放入 `FallbackDrops`，最终整块删除而不是放行未验证的 TS（`TestRangeDetectionFailsClosedWhenBlockCannotBeRead`）。媒体端点在裁剪 TS 生成失败时返回 502（HTTP 测试已覆盖成功/Range 路径；失败路径由实现保证不回退原始段）。这样不会泄漏广告，但代价是播放可能缺块；是否接受“宁可缺一段”属于产品取舍，见第 7 节。

## 5. 实现与数据契约

- `Site.ad_templates`：新增字段，旧 `rules.json` 读取时零值，缺失时行为与原版一致；写回前仍备份 `rules.json.bak_*`。
- 标记：`MarkRecord.ranges` 为可选数组；旧前端只发 `segs` 时 handler 保留现有 `ranges`（字段缺失≠清空），显式 `ranges:[]` 可清空。`start/end` 为段内视频秒（首帧=0），同一段不允许重叠区间；段号、有限值、上界、URL、类型均校验。
- 学习：`/api/learn/suggest` 接收 `ranges`，把相邻区间拼成一个模板（前一段标记到尾部、后一段从头部开始才拼接）；返回 `templates/template_failures/existing_templates`。`/api/learn/apply` 接收 `templates`，按 ID 去重写入 `ad_templates`，不改变 `detect_mode`、不写整段指纹/哈希。
- 检测：先执行原 `detectAds`（旧整段行为不变），再对有模板的站点运行 `detectRangeAds`。模板命中的块优先采用段内结果，旧的整段粗命中若与该块重叠则丢弃；未命中的块仍可被原判据整段处理。
- 输出：`PreviewResult` 新增 `trimmed_segs`、`ad_ranges`（不改变 `hits` 的整段语义）；`SegmentView` 新增 `ad_ranges`、`trimmed`；`ad` 只表示整段删除，不把段内裁剪冒充整段广告。旧 `/api/clean` 的 `code/msg/origin/link/url/Time` 形状不变。
- 前端测试页：新增“段内时间区间”输入（段号、起秒、止秒、类型、添加/删除）、每行“填区间”、行内区间徽标、表格类型显示段内广告、学习弹窗模板勾选与统计。当前实现是数值输入，不是时间轴拖拽；这是有意保留的最小原型 UI。
- `ffmpeg`/`ffprobe` 需在 PATH；新增代码只在站点有模板时触发模板提取，因此无模板站点没有额外依赖/网络成本。

## 6. 回归与可复核性

### 6.1 自动测试（均在本地运行过）

新测试全部通过（`go test` + `-v`）：

- `internal/core`：`TestShortDiscBlocks`、`TestMatchAdTemplateSynthetic`、`TestCacheKeyForSiteTracksTemplate`、`TestRangeDetectionFailsClosedWhenBlockCannotBeRead`、`TestRenderCleanM3URank`、`TestRealTemplateTrainOnBlockAHoldoutBlockB`、`TestHoldoutDifferentCreativeDoesNotFalsePositive`、`TestHoldoutFilm2SameCreativeOtherPosition`
- `internal/store`：`TestMarksSaveGetDelete`（含 `ranges` 持久化/重载）
- `internal/web`：`TestValidateMarkRanges`、`TestSafePlanPart`
- `node --check static/js/app.js`：通过。

另外运行既有稳定回归：`TestFindSite*`、`TestFingerprint*`、`TestKeepFingerprint*`、`TestLegacyModeUnchanged`、`TestGroupSpans*`、`TestStatsFromMarks`、`TestResolvePlaylist*`、`TestSegSeqKey`、`TestBuildClean_DiscBlock`、`TestFindAdsByDiscPair_Synthetic/PositiveBlock/TailPartial`、`TestBuildClean_DiscPair` 等，均通过（见最终回复的完整命令与结果）。

说明：仓库原生的 `zz_*` 测试有硬编码作者路径/外网依赖，且 `TestFindAdsBySequenceReal` 依赖外网，不能作为本次离线回归的稳定基线；本次没有修改它们。

### 6.2 端到端（真实 HTTP、真实 ffmpeg、真实 Edge）

隔离实例把仓库二进制复制到临时目录运行，数据目录由 exe 同级 `data` 决定；没有写仓库 `data/` 或现场 8091 实例。使用本地 fixture 服务托管**真实下载的 TS**，而不是伪造小视频。

**API 链路**（`api-e2e-summary.json`）：

1. login → `/admin/api/test`（film12，无模板）：12 段、0 裁剪；
2. 保存两条段内区间 → GET 回读 2 条 `ranges`；
3. `/learn/suggest`：0.875 s（复核轮 1.144 s），生成 1 个模板（496 帧 / 25 fps / 19.84 s / 100 个特征点）；
4. `/learn/apply`：0.028 s，规则写入 1 个 `ad_templates`，生成备份，`fingerprints=[]` 仍为空；
5. 重新 `/admin/api/test`：3.229 s（复核轮 4.024 s，主要差异是两次模板提取的抓取/解码耗时），12 段、`ads_segs=0`、`trimmed_segs=4`，四个区间精确为
   `3.92–13.08`、`0–10.68`、`4.00–14.04`、`0–9.80`（对应原段 150/151/450/451）；
6. 清空缓存后 `/api/clean` film6：1.678 s；再次命中 0.008 s；媒体首次 1.099 s、再次 0.0054 s；Range 206/189 B；裁剪 2,022,692 B/98 帧；
7. Edge 播放 film6 净化地址：到 `ended=true`、24.44 s、1920×960、无 HLS error / HTTP error。

**UI 链路**（`ui-result.json`）：

- Edge 登录 admin → 解析 film12 真实夹具 → 第 3 段点「列出切点」，拿到 `[0.000, 3.920, 4.360, 4.800, 10.680, 10.920, 11.960, 12.360, 13.103]`，并生成 14 个快捷区间（如 `3.920–13.103`）；点选快捷区间后输入框自动变为起 `3.920`/止 `13.103`；「看起点」加载原始第 3 段并定位到 `3.92 s` 暂停（`dur=13.16`、无 error）；
- 兜底路径：模拟 `/api/test/cuts` 返回 500（ffmpeg 不可用/崩溃）后，界面提示不用等它；点「看起点」加载原始画面，设 `currentTime=10.68` 后点「取当前为终点」，止秒自动写入 `10.680`——全程不调用服务端 ffmpeg 切点；
- 随后把第 3 段终点设为 `13.08`（实际视频末尾，不是 EXTINF 的 13.103），添加 `3,3.92,13.08` 和相邻段 `4,0,10.68`；测试脚本通过训练数据覆盖两处广告块，实际 UI 验收最终生成同一个完整模板并由模板自动定位 4 个段内区间；
- 打开“规则学习建议”，UI 生成“段内模板 1 · 19.84s · 496 帧 100 个特征点”，勾选可用并写入；
- 重新解析 film12：UI 显示“过滤广告段 0 / 段内裁剪 4 / 保留段 12”；第 3、4、9、10 行均显示段内广告区间；无整段广告被误删；
- 单段“播放”第 3 段的时长为 4 s（裁剪内容 3.92 s + 起始偏移），不再播放 13.16 s 原始段；
- 反馈场景复现：先把第 4 段（现实中第 151 段）整段标为“广告”，再用「段内时间区间」添加 `4,0,10.68`，确认框选择“同时撤掉整段标记”后，第 4 段标记按钮从“广告”回到“标记”，标记栏仅剩 2 个段内区间；
- 重新解析连续 film6，点“播放过滤后”，Edge 实际播放到 24.44 s `ended=true`；控制台/页面错误列表为空；截图 `ui-range-template-learning.png`、`ui-edge-clean-playback.png`、`ui-cuts-picker.png`。

**选择式切点说明**：`GET /api/test/cuts?token=&i=` 需要管理员会话。当前实现不再调用 ffmpeg 的 `select(scene)/showinfo`（用户服务器上 ffmpeg 7.0.2 在该滤镜上 SIGSEGV，换 `-fps_mode` 后仍崩溃）；改为只用 ffmpeg 把画面解码成 32×18 灰度帧，由 Go 计算相邻帧平均绝对差并取局部峰（阈值 10/255、最小间隔 0.2 s、最多 14 个候选），结果按 token+段号缓存。真实样本 `seg-150`/`seg-151`/`seg-450` 仍分别包含 `3.92`/`10.68`/`4.00`。另外增加了完全不依赖服务端 ffmpeg 的浏览器手选：原始单段播放时用 `video.currentTime` 逐帧定位，再「取当前为起点/终点」，即使切点接口失败也可完成标注。

### 6.3 复核轮（独立重跑，2026-12-24 13:29–13:32）

按“从干净状态重新验收”的要求，隔离数据目录清空后重跑，不复用上一轮进程/缓存：

- `go vet ./...` 退出 0；`go build` 退出 0；`node --check static/js/app.js` 退出 0。
- 定向回归 + 新增测试 **25 个 PASS / 0 FAIL**（`go test -count=1`）：站点匹配、指纹/保护指纹/旧模式、区间合并、重定向、DISC 块与双 DISC 净化、模板匹配、缓存键、失败回滚、真实样本 A→B 留出、不同创意不误命中、电影 2 同素材跨位置、标记区间校验。
- `go test ./...` 全量：`internal/store`、`internal/web` 通过；`internal/core` 有 **10 个既有失败**，全部与本次改动无关：
  - `TestFindAdsBySequenceReal`：外网 `fengbao12.com` 连接超时（21.9 s）；
  - 9 个 `TestZZ*`：硬编码 `C:\Users\00429\...` 样本路径不存在。
  - 把这些测试放到 **未经修改的 `f9074c7` 基线源码**上运行，`TestZZBuildCleanReal` / `TestZZBatchSiteCheck` / `TestZZVerifyFpStats` 以完全相同的“找不到路径”失败，证明不是本次回归。
- API 复核轮：`/api/clean` 冷 1.982 s、缓存 0.008 s；裁剪媒体冷 1.154 s、热 0.006 s；Range 206/189 B；Edge `ended=true`、24.44 s。
- 产物内容独立复核（不经过服务的自检断言）：
  - 服务生成的 `preview-trim3.ts` 与 `public-trim3.ts` 均为 **98 帧**，逐帧最近邻匹配严格等于源片段第 0–97 帧（`exact_seq=True`），**广告帧命中数 0**；重编码带来的平均灰度差 0.137/255。
  - 音频 173,056 样本（3.924172 s），与源音频最佳对齐偏移 1,024 样本（23.22 ms，等于 AAC 编码器延迟补偿量），末 150 ms 与源正片音频相关度 0.9937，未带入广告音频。
  - `raw=1` 原始代理仍为 327 帧 / 7,836,216 B，证明原始播放路径未被改写。
- **重启持久化复核**（新增 `accept-extra.json`）：`/api/clean` 生成缓存与计划 sidecar 后，杀掉并重启同一 exe/数据目录，不重新解析：
  - 净化 m3u8 200 且字节完全一致；
  - 裁剪媒体 200、字节 SHA-256 与重启前一致、仍为 98 帧；
  - `Range: bytes=0-187` 返回 **206**、188 B、`Content-Range: bytes 0-187/2022692`；
  - `/api/clean` 命中缓存（`Time=0.00s`，HTTP 往返 17.3 ms）。
- **旧客户端兼容复核**：先保存 2 条 `ranges`，再用只含 `segs`、不含 `ranges` 的旧载荷覆盖保存 —— `ranges` 仍保留 2 条；显式提交 `ranges: []` 才清空；同段重叠区间与越界段号均返回 `code=403`。
- **单段播放复核（验收中发现并已修复）**：此前 `handleTestSegment` 固定带 `raw=1`，点片段行的“播放”会播放未裁剪的原始段（实测 13.16 s）。现改为单段也走裁剪媒体，并用裁剪后的时长写 `EXTINF`/`TARGETDURATION`；Edge 复核单段 3 播放时长为 4 s（裁剪内容 3.92 s + 起始偏移），不再是 13.16 s。
- **服务器 ffmpeg 查找修复（range.3）**：`exec: "ffmpeg": executable file not found in $PATH` 是因为媒体工具解析只看 PATH。新增 `internal/core/media_tools.go`：按 `QCB_FFMPEG/QCB_FFPROBE`（或 `FFMPEG_PATH/FFPROBE_PATH`）→ exe 同目录及 `bin/tools/ffmpeg` 子目录 → PATH → 常见绝对路径（Linux `/usr/bin` 等、Windows `C:\ffmpeg\bin` 等）查找；错误信息给出安装/配置提示。/api/test/cuts 在抓取大 TS 前先检查工具。实测清空服务 PATH、把 ffmpeg/ffprobe 放在 exe 同目录时，切点接口仍返回 200 及 `[0, 3.92, 4.64, …, 13.103]`。
- **一键部署包（range.4）**：把 Windows/ Linux 两平台工具直接放进包内 `tools/`：Linux 为 ffmpeg/ffprobe 7.0.2 amd64 static（johnvansickle，GPLv3），Windows 为本地 2018 ffmpeg + gyan 2023 ffprobe；另加 `start.sh`/`start.bat`。Windows 包实测在 **PATH 清空**时依靠 `tools/` 仍能完成切点查询和 `/api/clean` 200；Linux 包做了 ELF64 x86-64 与权限（zip/tar 755）校验，但当前 Windows 主机不能直接执行 Linux 二进制。
- **内置 ffmpeg 7 参数兼容（range.5）**：用户服务器实测 range.4 报 `signal: segmentation fault -vsync is deprecated. Use -fps_mode ...`。改为用 `ffmpeg -version` 判断主版本：≥5 传 `-fps_mode passthrough`，旧版传 `-vsync 0`；切点/缩略帧命令均走该分支。单测覆盖 4/0/5/7 版本与参数映射，真实切点结果不变；Windows 一键包在清空 PATH 下 smoke 通过。
- **切点解码去滤镜 + 浏览器手选 + 旧版内置工具（range.6）**：用户服务器实测 range.5（`-fps_mode`）仍 `signal: segmentation fault`。改法：1) 用 ffmpeg 仅解码 32×18 灰度帧，Go 计算帧差局部峰，绕开 `select(scene)/showinfo` 滤镜；2) 页面新增「取当前为起点/终点」「上一帧/下一帧」，在原始单段播放上用 `video.currentTime` 手选，不依赖服务端切点接口；3) Linux 包内工具替换为更老的静态版本 ffmpeg 4.1.0 / ffprobe 5.2.0（npm installer 包，无动态依赖），Windows 保持原内置工具。Windows 一键包在 PATH 清空、内置 `tools/` 下验证：cuts 返回 `[0,3.92,4.36,4.8,10.68,10.92,11.96,12.36,13.103]`、`/api/clean` 200；Edge UI 模拟 cuts 500 时手选写入 `10.680`，正常切点选择式与后续学习/播放仍通过。
- **候选工具逐个验活 + 官方 ffmpeg 一键安装 + 浏览器模板学习（range.7）**：用户服务器实测 range.6 报 `ffprobe 不可用或输入异常: signal: segmentation fault`（内置静态 ffprobe 也崩）。改法：1) `mediaExecPath` 对每个候选真跑 `-version` 验活，SIGSEGV/超时的自动跳过，继续尝试 PATH/系统 `/usr/bin`，错误信息逐条列出失败原因；兼容 2018 `N-92722` 版本横幅；2) Linux 包新增 `install-ffmpeg.sh`（apt 安装 Debian 官方动态链接 ffmpeg）与 `diag.sh`；3) `/api/learn/suggest` 支持 `browser_templates`，服务端 ffmpeg 不可用时前端用 `<video>`+canvas 采样 32×18 灰度生成模板写回规则。Edge 模拟 `QCB_FFMPEG/QCB_FFPROBE` 为 exit 139 脚本：浏览器采样生成 19.84 s / 496 帧 / 50 特征点模板，0 条 console/page error。Windows 一键包 PATH 清空下仍返回 cuts 200 与 `/api/clean` 200。
- **宝塔免 .sh 一键修复（range.8）**：用户反馈宝塔文件管理器不能执行 `.sh`。新增管理员按钮「一键修复 ffmpeg」→ `POST /admin/api/system/install-ffmpeg`（仅 Linux、无外部参数、固定 apt/yum/apk 命令、5 分钟超时、安装后验活并清空工具缓存）。安装成功后自动重新列出切点；保留 range.7 全部能力。Windows 包实测守卫生效、正常 cuts 200。

### 6.4 关键证据文件

- `evidence/film1-boundary-3.88-3.92.png`：逐帧边界截图（ffmpeg 标签，减 0.08 s 即原始 PTS）
- `evidence/film1-151-cut-10.68.png`：第 151 段 10.40–10.88 s 逐帧截图（10.64 仍为广告，10.68 已是正片）
- `evidence/raw-ts-pes-nal-audit.txt`：自写 TS/PES/NAL/DTS/IDR 审计输出
- `evidence/api-e2e-summary.json`、`evidence/ui-result.json`：最终耗时、区间、共识与 Edge 状态
- `evidence/preview-clean-film12.m3u8`、`evidence/public-clean-film6.m3u8`：实际生成的净化列表
- `evidence/edge-public-clean-ended.png`、`evidence/ui-edge-clean-playback.png`：Edge 播放完成截图
- `evidence/ui-range-template-learning.png`：UI 模板学习弹窗截图
- `evidence/ui-cuts-picker.png`：段内切点选择式界面截图（快捷区间与切点按钮）
- `evidence/ui-manual-picker-fallback.png`：切点接口模拟失败后的纯浏览器手选截图（取当前为端点）
- `evidence/accept-extra.json`：重启持久化、旧客户端标记兼容、区间校验的复核结果

## 7. 还需你拍板的只有偏好取舍

以下三项实验已经给出事实和默认实现，但“哪个体验更好”不能由数据替你决定：

1. **首播等待 vs 接口等待**：我默认 lazy（解析 1.68 s 返回，播放到裁剪段时首次多 1.10 s/段、之后 5 ms）。若你的上游对 `/api/clean` 冷延迟更敏感、希望播放器首帧绝不卡，可改 eager/后台预热；代价是解析接口更慢或需要额外工作人员调度。
2. **失败时跳过内容 vs 整体失败 vs 放行**：我默认“未验证整块直接裁掉、媒体生成失败返回 502”，优先不出广告。若用户更不能接受少一段画面，可改为 `/api/clean` 返回不可用/错误（更显式）、或产品层展示提示；放行未净化段不应作为静默默认。
3. **段内标记的交互形态**：我保留数值输入（段号+起秒+止秒）作为最小可用 UI；时间轴拖拽、波形/缩略帧辅助标注会显著提高易用性，但不是实验能决定的功能优先级，可后续再做。

另外提醒一项能力边界（不是偏好）：当前模板要求同一创意素材；同一广告活动换剪辑版本时不会误删，但需要再标一个模板。若要求“换素材也自动识别”，需要更大量标注和语义/多帧模型，不属于本最小原型的交付范围。
