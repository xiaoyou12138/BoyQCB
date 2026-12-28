# v1.3.3-rc.7 发布说明（2026-12-28）

> 预发布版本：`1.3.3-rc.7-cue-lib`。重点是西瓜（xg）`cueblock` 的**段内定界**与**站点规则界面补齐**。

## 本版更新

### 1. 西瓜 cueblock：插播位段内定界

- **跨插播位重复素材自监督**（`cue-selfsup-v4`）：只有被证明在两个插播位重复投放的帧才会被删/裁；正片前缀、后缀保留。
- **边界修正**：去掉 1 帧偏置，按视频硬切点吸附（`snapCueToCuts`），同一插播位内已确认广告之间的短空档按广告补齐（`fillCuePodGaps`）。
- **源站「PNG 壳」TS 兼容**（`cue-selfsup-v3`）：剥离 TS 负载前的非 TS 前缀后再解码，修复个别插播位首段解码失败导致的整块误判。
- **站点广告素材库**（`cue-selfsup-v4`，`cache/<站点>/adlib.json`）：
  - 多插播位长片走自监督，并把已确证的广告帧写入站点素材库（去重合并，单套 ≤640 帧、站点 ≤8 套）；
  - 单插播位短片（如 15–30 分钟片）把插播位首段/末段与素材库逐帧比对定界；无匹配时保守保留整块，不误删正片。
- **长电影多插播位**：`data/rules.json` 的 xg `cue_seconds` 扩为 `[600, 1820, 3640, 6060]`，覆盖约 2 小时电影在约 10 / 30 / 60 / 100 分钟处的 4 个插播位。
- `CueSelfSupVersion` 升为 `cue-selfsup-v4`，旧版错误缓存自动失效重算。

### 2. 站点规则界面补齐 cue 参数（本轮修复）

- 站点编辑弹窗在「检测方式 = cueblock」时显示并回显 4 个明规则字段：`cue_seconds`、`cue_window`、`cue_max_block_sec`、`cue_max_block_segs`；其他检测方式自动隐藏且不提交。
- 保存前校验：`cue_seconds` 去重排序；非法字符 / 负数 / 非整数 / cueblock 空时长段均拦截并提示；非 cueblock 不发送 cue 字段，不改动其他站点规则。
- `PUT /admin/api/sites/{id}` 缺省字段继承旧值：`keep_fingerprint*`、`ads_hashes`、`ad_templates`、`range_gate_k`、`range_block_policy` 以及全部 `cue_*`；请求中显式给出的值（含空数组 / 0）仍以请求为准。修复了「界面编辑西瓜 → 保存 → cue 配置被清空」的问题。

### 3. 解析与净化

- `cueblock` 净化仍为异步快返回：`/api/clean` 立即给出缓存地址，后台准备完成后净化列表就绪；常见耗时参考 README。
- 段内裁剪结果全部以站点规则 / 标记学习为准：模板、哈希、保护指纹均优先继承，不会因站点编辑丢失。

## 实测样本（本机 8091，版本 `1.3.3-rc.7-cue-lib`）

| 片源 | 形态 | 结果 |
| --- | --- | --- |
| 52233（xgplay17） | 长片、两插播位 | 552 段；4 段段内裁剪 + 整删 1 段 |
| 53551 / 53544 | 长片、两插播位、素材 B | 各自 4 段裁剪 + 1 段整删（穿插位边界核对通过） |
| 53095（xgplay17） | 长片、两插播位、素材 B | 689 → 687 段；150/152/451/453 段内裁剪，151/452 整删 |
| 53627（xgplay17） | 短片、单插播位、素材 A | 225 → 224 段；150 `[0,4.00s)`、152 `[5.52,7.76s)`，151 整删；判定依据「站点广告素材库」 |
| 61675（xgplay20） | 约 2h09m 电影、4 插播位 | 1938 → 1918 段；整删 150–154、455–459、910–914、1515–1519，0 段内裁剪 |

- 61675 全片 330 个 DISCONTINUITY 块首段逐块解码 + 素材库比对，只有 8 个块（4 个插播位）含广告帧；其余 322 个块 0 广告帧。
- 规则界面：真实浏览器打开西瓜弹窗可见 `600,1820,3640,6060 / 8 / 35 / 5`；清空或填入 `600,abc` 被拦截；实际点击保存后 xg 规则与保存前一致。

## 发布产物

- `Boyqcb-v1.3.3-rc.7-linux-amd64.tar.gz` / `.zip`（`Boyqcb`，带 `README.md`、`RELEASE-NOTES.md`、`start.sh`、`data/.htaccess`）
- `Boyqcb-v1.3.3-rc.7-linux-arm64.tar.gz` / `.zip`
- `Boyqcb-v1.3.3-rc.7-windows-amd64.zip`
- 独立二进制（Windows `.exe`、Linux `amd64` / `arm64`）
- `Boyqcb-v1.3.3-rc.7-SHA256SUMS.txt`

Linux 包不内置 FFmpeg，本版段内检测 / 裁剪需要系统已安装 `ffmpeg` 与 `ffprobe`，并提供 `install-ffmpeg.sh` 一键安装脚本（Debian / Ubuntu 优先）。包内不含 `data/rules.json`、`cache/`、`logs/`；升级现有服务器时请**只替换可执行文件并备份 `data/`**，不要覆盖现有站点规则与运行数据。

## 测试与已知问题

- 本地 `go vet ./...`、`node --check static/js/app.js` 通过。
- `go test ./internal/web ./internal/store` 通过；core 相关回归（cueblock、cue 自监督 / 素材库、缓存键等）通过。
- 仓库既有 `TestFindAdsBySequenceReal` 为真实外网用例，本地运行因 `fengbao12.com` 连接超时失败，与本版改动无关。
- `benchdata/` 中的真实 TS 固件不随仓库发布；相关测试在缺少固件时会自动 `t.Skip`，不影响普通构建。
