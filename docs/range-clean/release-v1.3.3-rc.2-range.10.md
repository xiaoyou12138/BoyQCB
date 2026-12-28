# v1.3.3-rc.2-range.10：真实源站段内广告「秒级」解析

- 构建时间：2026-12-26（Asia/Shanghai）
- 用途：临时测试包，不是正式发布
- 直接针对用户实测：`svip.xgplay20.com/2026-12-25/60785_…`（658 段 / 44 分钟 / 120 个短块），测试页解析约 2 分钟后仍未完成；`/api/clean`（JSON）很快但没去掉段内广告。

## 根因（用真实数据复核）

1. **慢**：该片被切成 **120 个 DISCONTINUITY 短块**（每块 ~20s）。旧逻辑对每个短块都下载全部 TS（≈658 段、约 300MB）并 ffmpeg 解码，再逐块做模板匹配。本机复现基线：测试页同步解析 **96.85 s**；用户服务器带宽更差 → 两分钟。
2. **JSON 快但广告还在**：`range.9` 把扫描移出同步链路后，`/api/clean` 先返回旧整段结果，段内广告要等后台扫描完成才生效；后台扫描正是上面那条几分钟的路径。

## 本次做法

### 1. 重复内容 HEAD 预筛（主路径）

同一支广告在同一片里会**重复投放**（本例 150–154 与 455–459 两处，逐段字节完全相同）。先用 `HEAD` 读每块首段的 `ETag`/`Last-Modified` + `Content-Length`：

- 120 个块 = 120 个 HEAD，24 路并发，实测 **≈165 ms**（对比：完整扫描 96.85 s）；
- 只在「多个不同块里重复出现」的内容上做像素匹配；
- 内容签名（逐段 ETag 序列）完全相同的块只解码 **一个代表块**，命中后把精确区间按段号复制回等价块（`scanned_blocks=2 / candidate_blocks=4 / total_blocks=120`）。

### 2. 播放列表时长预筛（兜底）

没有重复内容时（广告只出现一次的片源），改用纯播放列表时长挑候选：单块时长 ≈ 模板时长，或**相邻两块之和** ≈ 模板时长（覆盖「广告被切成 13s+7s 两个块」的片源）。不下载任何 TS；候选 >12 组就不启用，避免假快。

### 3. 首次请求直接返回精确结果

`/api/clean` 会先用预筛同步试一次：命中就直接返回去掉段内广告的净化列表（**不再先给未去广告的旧结果**）。预筛不可用/未命中时才回到后台扫描并提示「后台识别中」。

### 4. 解码侧的小优化

- 同一候选块内的段 **≤4 路并发抓取**（解码仍按原段序拼接，帧号/逐段映射不变）。
- 并发单元只有 1–2 个时，按核数把单元内 ffmpeg 解码线程上调（最多 8），不再固定 2 线程白等。
- 修复：并行单元整组抓取/解码失败时返回 `nil` 切片导致越界 panic；并发写净化缓存临时文件冲突（两个请求同 key 会互相截断）。

## 实测（本机 Windows，真实源站真实网络）

| 指标 | 改前（range.9） | 改后（range.10） |
| --- | --- | --- |
| 测试页同步解析（658 段 / 120 块，冷） | **96.85 s** | **2.00 s**（真进程实测；多次 1.76–2.63 s，约 **48–55×**） |
| 测试页第二次解析（命中扫描记录） | — | **0.35 s**（约 **280×**） |
| 段内广告结果 | 10 段 | **10 段（完全一致）**：150–154、455–459 |
| `/api/clean` 首次请求（冷，无扫描记录） | 毫秒级返回，**但广告仍在**（后台 2 分钟） | **2.10 s 返回，10 段广告已删除** |
| `/api/clean` 第二次（命中缓存） | — | **0.043 s** |
| 净化列表 URI 数 | 658 | **648**（658−10） |
| 预筛审计 | — | `mode=duplicate-head`、`total_blocks=120`、`candidate_blocks=4`、`scanned_blocks=2`、`duplicate_groups=2`、`sampled_segments=120` |

改后时间去向（trace）：CDN 播放列表往返 ≈0.9 s（冷 DNS/TLS）+ HEAD 预筛 ≈0.17 s + 两个代表块下载解码 ≈0.7 s。再往下压只能靠「不下载/不解码」，那会牺牲已验证的边界精度，本次不做。

本版顺带修的两个稳定性缺陷（都由新回归测试抓出来）：

- 并行单元整组抓取/解码失败时返回 `nil` 切片 → 调用方越界 panic；
- 候选块抓取提前返回时留下 `nil` 输入项 → 解码阶段空指针 panic（真进程 e2e 里复现并修复）。

## 与 range.9 的关系

- 保留：异步扫描 + `scans/<key>.json` 持久化、S3 并发单元、S0 多锚点边界、S1 播放列表复用、S2 pipe 解码、S4 Go 数帧、S5 预热、S6 码率闸门（默认关）。
- 新增：`internal/core/range_prefilter.go`（HEAD 重复内容预筛 + 时长预筛 + 等价块折叠/结果回填）、`range_prefilter_test.go`（3 个守门测试）。
- `RangeCleanVersion` 升到 `range-clean-v3`：预筛改变了扫描候选与记录结构，旧 v2 扫描记录必须失效，否则会继续返回「整片扫过但没命中」的旧结论。

## 回滚

- 预筛开关：把 `rangePrefilterMinBlocks` 调成极大值（或删掉 `detectRangeAdsFast` 调用）即回到 range.9 的「异步 + 后台全量扫描」行为；
- 完整回滚：`RangeCleanVersion` 回 `range-clean-v2` 并移除预筛调用（旧扫描记录继续可用）。

## 已知边界

- 预筛是**候选缩小**，不是判定：命中仍由真实解码帧 + 模板比对决定；预筛不可用/未命中会退回后台全量扫描，不会漏广告，但那条路径仍然是分钟级。
- 源站不返回 `ETag`/`Last-Modified` 时，重复内容预筛不启用，只能靠时长预筛或后台扫描。
- 时长预筛在「正片块时长也接近模板时长」的片源上可能候选过多（>12 组）而放弃，此时退回后台扫描。
- 广告和正片同块、且广告只出现一次、且时长对不上的极端片源，仍走后台全量扫描。

## 验证与产物

- `go test ./internal/core -skip '^(TestZZ|TestFindAdsBySequenceReal$|TestLive)'`：**通过**（`ok 410.160s`，日志 `verify/range10/core-test.log`）。
  排除项都是既有环境依赖：9 个 `TestZZ*` 硬编码另一台机器的 `C:\\Users\\00429\\…` 路径；`TestFindAdsBySequenceReal` 依赖外部片源；`TestLive*` 是本次新增、默认跳过的真实源站探针。
- 新增单测：`TestRangePrefilterFindsDuplicateBlocks`、`TestRangePrefilterNoSignatureFallsBack`、`TestRangeDurationPrefilterMatchesAdLength`、`TestAsyncRangeScanColdPathAndPersist`、`TestPreviewConsumesPersistedScan`。
- 真进程 e2e：`e2e_backend.py`（本地夹具）与 `e2e_ui.py`（Edge 测试页）全通过；真实源站 `e2e_live_clean.py` 见上表。
- `go vet ./...`、`node --check static/js/app.js`、`git diff --check` 通过。
- 包内校验见 `SHA256SUMS.txt`；压缩包签名见同名 `.sha256.txt`；打包脚本 `tools/package_release.py` 会重新解压校验。
