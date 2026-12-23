# Hub 仓 AI 约定

## 事实源与契约（硬性）

- hub 编译自包含：本仓 `go.mod` 无 replace。wire 协议唯一真源 = `internal/runner/exec/api/v1`，hub 与 exec **直接 import 同一份类型**（无快照、无镜像步骤，类型漂移在编译期即不可能发生）。
- 协议变更规则见 docs 仓 `shared/ADR-dispatch-durable-queue.md` §8。兼容策略只增不改，枚举字符串值持久化在 DB 中不可变；hub 私有状态（如 `PendingQueue`）与 hub 侧校验（如 `ValidTaskType`）放 `internal/run/models/wire_ext.go`，**不放协议包**。
- 依赖方向由 `./hack/wire-boundary.sh` 守卫（CI 步骤 Wire boundary）：hub 二进制禁 import `internal/runner/exec/{execmode,jobbuild,config}`；协议包只能是叶子（import 白名单：`encoding/json`、`k8s.io/api/core/v1`、`k8s.io/apimachinery/pkg/apis/meta/v1`）。改协议后若此脚本变红，说明依赖方向被破坏，不要绕过。
- `swagger/{docs.go,swagger.json,swagger.yaml}` 由源码注解生成且已入库（`cmd/hub/main.go` 空白导入，编译必需）。改 handler 注解后必须跑 `make swagger-sync` 并提交生成物；不要手改生成物。
- swagger 注解的类型引用只能用短包名（如 `service.X`），别名或完整 path 解析不到，类型名须跨 service 包唯一。

## 两套 gate 与适用时机（硬性）

平台有两套独立治理机制，改不同东西走不同 gate，不要混用：

| 改什么 | 走哪套 | gate |
| --- | --- | --- |
| 契约 / 协议 / 注解 / 生成物 | 契约 gate（本文件上文） | `make swagger-check`、`./hack/wire-boundary.sh`、`python ../software-distribution-platform-docs/shared/governance/sync.py --check --repo hub` |
| AI 行为 / 验证举证 / 红线 | harness 审计（governance/） | `governance/redlines.yaml` 的机器判据；审计建议走 miss-log 回流，本人不自评风险、不改红线 |

- harness redlines 的**同构键**（forbidden_words / ai_writable_paths / thresholds / protected_paths）权威在 docs 仓 `shared/governance/redlines.base.yaml`；本仓 `governance/redlines.yaml` 的 `@sdp-governance BEGIN/END` 块由生成器写入，**不要手改**（CI 会 FAIL）。改同构键先改 base 再跑 `python <docs>/shared/governance/sync.py`。
- 仓特化键（risk_patterns / review_required_paths / static_risk_allowlist）在本仓维护。
- 契约 gate 若漏检（例如生成器解析不了的写法），写进本仓 `governance/miss-log.md` 走漏检回流，不要只在聊天里提。

## 提交前 gate

完整 gate（gofmt 必须排第一位：毫秒级，放最后等于白跑）：`gofmt -l $(git ls-files '*.go')` 为空 && `make swagger-check` && `go vet ./...` && `go build ./...` && `go test ./...` && `./hack/wire-boundary.sh` && `python ../software-distribution-platform-docs/shared/governance/sync.py --check --repo hub`

## 正文与指路

- 设计文档事实源：docs 仓 `hub/index.md`、`shared/DATA-MODEL.md`（执行模型 §6 权威在 hub）。
- 本文件只写 why 与指路，不复制任何枚举或字段清单。
