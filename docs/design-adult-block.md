# 成人内容拦截（`route.adult_block`）方案

**状态**：已实现并部署到 92（2026-12-09，`0886e8a`），**开关仍为 `false`**，线上行为未变。
验收记录：`mihomo -t` 通过；`/var/lib/leap/mihomo/rule-sets/` 下 `category-porn.mrs`（51 KB）与 `nsfw.txt`（1.9 MB / 103,462 条）已安装；`GET /api/adult-block` 返回 `{"enabled":false,"rule_set_installed":true,"allow":[]}`；`subscriptions[]` 与部署前备份逐字节一致。实验节点未部署。
**参考**：`../turnout-gateway` 的已上线实现（`CHANGES-FROM-UPSTREAM.md` §九、`internal/mihomo/rules.go`、`internal/api/adultblock.go`、`scripts/stage.sh`），同一引擎版本（mihomo v1.19.26）。

---

## 1. 结论

1. **两份域名名单，全部 REJECT**：

   | tag | 来源 | 规模 | 交付形式 |
   |---|---|---|---|
   | `category-porn` | MetaCubeX meta-rules-dat | 6,520 | `.mrs`，条目本身是 `+.domain` |
   | `nsfw` | HaGeZi `nsfw-onlydomains.txt` | ~9.07 万 | 纯文本，stage 归一化为 `+.domain` 后以 `format: text` 加载 |

2. **两条 `RULE-SET,<tag>,REJECT`**，插在 `geosite-cn,DIRECT` **之前**（首条匹配：放后面则国内托管的成人站点会先命中 CN 直连，拦不到）。
3. **开关默认关**：`data_plane.route.adult_block: false`；误杀豁免 `adult_block_allow`（`DOMAIN-SUFFIX`，排在 REJECT 之前，与参考实现一致）。
4. **文件随部署包无条件下发**：`stage.sh` 抓取并硬门禁，`install.sh` 整目录安装；API 在文件缺失时**拒绝开启**（409），避免"以为在拦"。
5. **API/UI 可运行时开关**：`GET/PUT /api/adult-block` + 控制台卡片；翻转后热重载 mihomo，不需要重启、不下载文件。

---

## 2. 与参考实现的差异（leap-gateway 适配）

参考项目可以直接照搬的部分（配置形态、API 语义、stage 归一化、`+.domain` 的结论）全部沿用。需要适配的只有下面五处：

### 2.1 `install.sh` 只安装 `*.mrs`

leap-gateway 的 `deploy/node/install.sh` 现在只复制 `rule-sets/*.mrs`（第 237 行），并以此做存在性检查。`nsfw.txt` 会被漏掉，mihomo 启动时只打一行 "no such file"，规则静默匹配空。

- **方案**：安装时同时复制 `*.txt`，保留 `.mrs` 的 sanity 检查不变。
- **不采用**"stage 时把 nsfw 转成 `.mrs`"：`stage.sh` 跑在构建机（macOS），它下载的是 linux/amd64 的 mihomo 二进制，不能在本机执行 `convert-ruleset`；为一次构建引入容器/交叉执行不值得。`format: text` 在 v1.19.26 上与参考项目同版本验证过。
- 这也意味着 `internal/mihomo.ruleProvider` 要接受 `format` 参数（目前硬编码 `mrs`）。

### 2.2 per-terminal 模式下的豁免目标

参考实现在 overseas 模式下把豁免域名直接送往 `out` 选择器。leap-gateway 有 per-terminal：若豁免域名走 `out`，这台终端的流量会被分散到不同出口，正是 `rules.go` 里明确要避免的"同一终端多 IP"模式。

- **方案**：overseas 模式下豁免规则复用 `domainRule()`（per-term 开启时是 `SUB-RULE,(DOMAIN-SUFFIX,<d>),perterm`）；whitelist 模式下仍然是 `DIRECT`（与 `MATCH,DIRECT` 一致）。
- 为此需要把 `buildRules` 里 perterm 的计算块和 `domainRule` 闭包**上移**到 CN 直连规则之前（它们只依赖 `outbounds`，没有顺序耦合，属纯移动）。

### 2.3 渲染器状态重播

`Renderer.cfg` 是构造时按值捕获的，已有 `SetWhitelist` / `SetFakeIPSkip` 解决同类问题。新增 `SetAdultBlock(enabled bool, allow []string)`，并在 `internal/api/whitelist.go` 的 `rerenderAndReload` 中与 `SetWhitelist` 并列调用——这样任何入口触发的重渲染都会带上当前开关值。

### 2.4 `--validate` 增加一致性检查

参考项目只有"PUT 时 409 + stage 硬门禁"。leap-gateway 的 `cmd/gateway/main.go` 已经对 pool rule_sets 做启动校验，顺手补一条：`adult_block: true` 时两份文件必须存在，否则 `mihomo -t` 之前就失败，错误信息比 mihomo 的日志清楚。

### 2.5 部署路径

走 `make redeploy-92`（yaml-first，按 CLAUDE.md 的硬规则：**不改动 nodes 的 `subscriptions[]`**）。新字段在旧 yaml 上缺省为 `false`，因此部署本身不改变任何行为，开启是第二步的显式动作。

---

## 3. 规则顺序

overseas（默认）+ per-terminal 开启：

```
IP-CIDR,<LAN>,DIRECT,no-resolve
[adult_block] DOMAIN-SUFFIX,<allow>,SUB-RULE …,perterm     # 或 out
[adult_block] RULE-SET,category-porn,REJECT
[adult_block] RULE-SET,nsfw,REJECT
RULE-SET,geosite-cn,DIRECT
RULE-SET,geoip-cn,DIRECT,no-resolve
[pools] …
MATCH,out | SUB-RULE,(MATCH),perterm
```

whitelist 模式下豁免目标是 `DIRECT`，其余不变。REJECT 规则与终端无关，per-term 开启时也只有一份。

---

## 4. 改动清单

| 文件 | 改动 |
|---|---|
| `internal/config/config.go` | `RouteConfig` 增加 `AdultBlock bool`、`AdultBlockAllow StringList` |
| `internal/mihomo/rules.go` | 常量 `rsPorn`/`rsNSFW`；`AdultRuleSets`（tag/file/format 单一事实来源）；`ruleProvider` 增加 `format` 参数；`buildRuleProviders` 在开关开启时声明两个 provider；`buildRules` 插入豁免 + REJECT，并把 perterm/domainRule 上移；allow 归一化 |
| `internal/mihomo/renderer.go` | `SetAdultBlock(enabled, allow)`，`stateMu` 下写入 |
| `internal/api/api.go` | `Renderer` 接口加 `SetAdultBlock`；注册 `GET/PUT /api/adult-block` |
| `internal/api/adultblock.go` | 新增：GET 返回 `{enabled, rule_set_installed, missing, allow}`；PUT 翻转开关/替换豁免，缺失文件时 409，`allow` 省略=不变、`[]`=清空，无变化直接返回，持久化后 `WithoutCancel` 重渲染 |
| `internal/api/whitelist.go` | `rerenderAndReload` 中重播开关与豁免 |
| `internal/api/*_test.go` | 测试里的 fake renderer 补 `SetAdultBlock` |
| `cmd/gateway/main.go` | `--validate`：开启时校验两份文件存在 |
| `scripts/stage.sh` | 无条件抓取两条 URL；`nsfw.txt` 归一化为 `+.domain`；两份文件硬门禁 |
| `deploy/node/install.sh` | 同时安装 `rule-sets/*.txt` |
| `configs/gateway.example.yaml` | `adult_block` / `adult_block_allow` 注释与默认值 |
| `web/src/types.ts` `web/src/api.ts` | `AdultBlockState` 类型与 `getAdultBlock`/`putAdultBlock` |
| `web/mock/data.ts` `web/mock/plugin.ts` | mock 端点 |
| `web/src/pages/Whitelist.tsx` | 「成人内容封禁」卡片：开关 + 豁免编辑 + 边界说明 |
| `docs/api.md` | 端点速览 + GET/PUT 章节 + 错误码（409） |
| 测试 | 见 §6 |

---

## 5. 关键细节

**`+.domain` 是硬要求。** mihomo 的 `behavior: domain` 对裸域是精确匹配：裸 `example.com` 不命中 `www.example.com`。参考项目用 v1.19.26 实测确认（裸域不命中 `www.`，`+.` 命中），并确认 MetaCubeX 的 `category-porn.mrs` 编译产物本来就是 `+.` 形式。HaGeZi 上游是裸域，stage 必须逐行改写：

```
裸域 → +.裸域；*.x → +.x；.x → +.x；注释/空行/含空白或斜杠的行丢弃
```

**allow 归一化**（渲染器和 API 各做一次，容忍手写 yaml）：小写、去首尾空白、依次剥掉 `+.` `*.` `.` 前缀；拒绝空值、空白、含 `/` `:` 的疑似 URL；去重；输出按 `DOMAIN-SUFFIX` 精确下发。

**PUT 语义**：`enabled` 必填；`allow` 省略表示保留原列表，显式 `[]` 才清空（同一张卡片上编辑开关不能顺手清掉豁免）；值未变化时直接返回、不触发重渲染（避免 3–5 秒连接中断）。

**为什么文件缺失必须 409**：mihomo 对不存在的 rule-provider 只记日志并继续服务，规则匹配空——开关显示"已开启"但什么都没拦。stage 硬门禁 + install 复制 + validate + API 409 四道，任何一道掉链子都能被发现。

**边界（写进 UI 文案与 `docs/api.md`）**：这是域名名单匹配，不是内容识别。不覆盖 ECH 加密 SNI、纯 IP 无 SNI、sniffer 端口范围外的流量、平台内/图片搜索/即时通讯里的内容；命中表现为连接重置，没有提示页。健康、性教育、LGBT 类资源常被名单误杀，`adult_block_allow` 是唯一逃生口。

---

## 6. 测试

沿用参考项目的用例形状（`turnout-gateway/internal/mihomo/renderer_test.go:1000-1100`、`internal/api/adultblock_test.go`）：

1. **渲染**：
   - 开启后两条 REJECT 出现在 `geosite-cn,DIRECT` 之前；
   - 关闭时规则与 provider 都不出现（与当前输出逐字节一致）；
   - provider 的 `format` 分别是 `mrs` / `text`；
   - allow 归一化：大小写、`+.`/`*.`/`.` 前缀、去重、非法项跳过；
   - allow 规则在 REJECT 之前；whitelist 模式目标是 `DIRECT`；overseas+perterm 模式目标是 `SUB-RULE…,perterm`。
2. **API**：缺任一文件时 PUT `enabled:true` 返回 409 且不改配置；GET 的 `allow` 永不为 `null`；PUT 缺 `enabled` → 400；非法 allow → 400；无变化不触发重载；省略 allow 保留、`[]` 清空。
3. **validate**：开启 + 文件缺失 → 启动校验失败。

---

## 7. 部署与验收

1. `make stage`：tarball 内应含 `rule-sets/category-porn.mrs` 与 `rule-sets/nsfw.txt`；缺任一份 stage 直接失败。
2. 先在实验节点 `10.100.6.15` 部署（单网卡 bypass 节点，已有记录），确认 `mihomo -t` 通过、启动日志里两个 provider 加载成功（不是 "initial rule-set … error"）。
3. 客户端验证：
   - 名单内一个域名：连接被重置（`curl` 报 connection reset）；
   - `https://example.com`、国内站点：不受影响；
   - `route.mode` 两种模式各测一次；per-term 节点抽查豁免域名仍走原出口。
4. 生产 92：`make redeploy-92`（yaml-first，subscriptions 原样回填）。部署后开关仍为 `false`，确认线上行为无变化，再开启。
5. 开启方式二选一：节点 yaml 写 `adult_block: true` 后 redeploy；或 `PUT /api/adult-block`。注意 92 的 API 是 HTTPS-only 且 pin 证书，Mac 作为飞连终端直连不到 18080，需 `ssh -L` 转发；token 若未设置需由操作者决定，不擅自设置。
6. 回滚：PUT 关闭，或 yaml 改回 `false` 后 redeploy。规则文件留在磁盘上无副作用。

---

## 8. 风险与明确不做

- **名单时效**：两份表随部署包固化，更新需要重新 stage + redeploy。现阶段不做运行时下载；若后续要做，可接 `internal/rulesets.Manager`，但"开启前必须确认文件存在"的语义要保留。
- **误杀**：9 万条的社区名单必然有误杀，尤其是性教育、医疗、社交平台上的创作者子域。上线后观察连接重置集中的域名，用豁免列表收敛。
- **资源**：两个 domain provider 常驻内存约几 MB，与现有 geosite 规则集同量级。
- **不做**：内容识别、TLS 解密、广告拦截（参考项目有独立的 `route.ad_block`，属另一件事，可另行评估）。

---

## 9. 待定

1. 默认值保持 `false`（与参考项目一致），由操作者在节点上开启——需要确认是否希望 92 上线即开启。
2. 是否把拦截命中写入通知/审计（当前 REJECT 只体现在连接失败，没有事件）。若后续接了跨境访问日志，可顺带统计命中量。
