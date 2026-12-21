# software-distribution-platform-hub
软件发布平台控制面。技术栈：go gin框架。

## 本地开发 / 管理命令

管理命令入口为本仓 `Makefile`（`make <target>`，`make help` 可列出全部）；服务启停、清理的底层实现见 `hack/svc.sh`。**本仓自包含：所有命令只依赖仓内脚本（`hack/svc.sh`、`build/hub/build.sh`），不依赖仓库外的任何脚本。** 打包/部署形态说明：

- **构建产物统一落在 `output/` 下**（`make build` 的 `output/bin/hub`、`make package` 的 `output/{charts,images}/` 与交付包），清理即一条 `rm -rf output`；
- `package` 产物（交付包）默认版本 `26.12.0`、架构 `amd64`（命名规范见 docs 仓 `shared/VERSIONING.md`）；
- **起服务**：`make start-dev`（后台运行，pid 文件 + 进程组管理）→ `make stop-dev`；产出镜像 / 交付包用 `make package`；
- hub 的线协议类型（exec 闭包 `internal/runner/exec/api/v1alpha1` 的派生快照）位于 `internal/runner/hub/`，hub 可独立构建。

| make target | 作用 |
| --- | --- |
| `make build` | 编译二进制到 `output/bin/hub`（`go build ./cmd/hub`） |
| `make package` | 组件打包：交叉编译 → 运行时镜像 + docker save + charts → 交付包 `output/hub_<version>_<arch>_<北京时间秒级时间戳>.tar.gz`（如 `hub_26.12.0_amd64_20261130164426.tar.gz`；默认 x86，`make package VERSION=<v> ARCH=arm64` 或 `build/hub/build.sh [version] [--amd64|--arm64]` 指定架构） |
| `make package-all` | **打包本仓全部镜像**：串行执行 `build/runner/build.sh`（执行镜像）→ `build/hub/build.sh`（hub），任一失败即停。两者共用 `output/`，并行会互相清掉中间产物，**日常交付用这个入口**而不是分别手跑两个 `build.sh`；参数同 `package`（`VERSION` / `ARCH`） |
| `make start-dev` | 启动本地开发服务（`hack/svc.sh start`：pid 文件 + 进程组管理，启动前自动清理旧实例；`go run ./cmd/hub`） |
| `make stop-dev` | 停止本地开发服务（`hack/svc.sh stop`，按 pid 文件 + 进程特征兜底清理） |
| `make clean` | **先停本地服务**，再删生成物（`output/ .run/ coverage/`、历史位置 `bin/`、仓根裸编译二进制、散落单文件），保留下载依赖与工具链；**`swagger/` 下的 swaggo 生成物已入库，默认保留** |
| `make clean NO_STOP=1` | 同上，但跳过停服务（CI / 无服务场景） |
| `make clean PURGE_DOCS=1` | 同上，但**连 `swagger/` 的 swaggo 生成物一起删**（删后 `make build` 必挂，需 `git checkout -- swagger/` 恢复） |
| `make clean-deep` | 本仓彻底清理（删生成物，同 `clean`）；不删下载依赖/工具链，删除范围严格限定在本仓目录内（不触碰仓库外的共享资源） |

## 镜像构建环境要求（containerd 路线）

版本要求见 docs 仓 [`shared/BUILD-TOOLCHAIN.md`](https://github.com/rouroumaibing/software-distribution-platform-docs/blob/main/shared/BUILD-TOOLCHAIN.md)。

## 模块地图（`internal/`）

| 模块 | 职责 |
| --- | --- |
| `artifact` / `cascade` | 制品库（上传/下载/GC）；跨资源级联删除契约（409 verdict） |
| `catalog` / `component` / `pipeline` / `run` | 服务树、组件、流水线定义与运行（含 C-06 serial 调度派生、`GET /runs/:id/stage-progress` 按 `TaskRun.StageName` 聚合） |
| `target` / `environment` / `environmentgroup` | 目标注册表（含 enroll-token、`agent_ops` 台账全链路：状态机 `queued→running→succeeded\|failed` + 派发 + SSE）、环境（§7.12 对接、test/exec）、环境分组 |
| `credentials` | 凭据托管：AES-GCM 信封加密落库（`codec`，API 只回 `xxxSet`），`parse-kubeconfig` 结构化解析（拒绝 exec 插件） |
| `keycloak` / `permission` / `middleware` | 身份域（org 组运行时预置 `EnsureGroup("/org:<slug>")`）、两层 RBAC 引擎、鉴权/审计中间件 |
| `org` / `search` / `packageversion` / `gateway` | 组织（触发 KC 组预置）、⌘K 搜索后端、版本矩阵（`GET /package-versions`，读 `PACKAGE_VERSION_*`）、runner 出站回连 WS 网关 |
| `notification` | 通知中心：把待审批运行聚合成铃铛通知流（`GET /notifications`，接线在 `cmd/hub/main.go`） |
| `db` / `config` / `common` | AutoMigrate（**只加不删**）、环境变量装配、响应壳/CRUD 泛型注册 |

- **schema SSOT = AutoMigrate + `migrations/`**：列新增交给 AutoMigrate；删列/改名/列宽变更写 `migrations/*.sql`（幂等，现库需手工 `kubectl exec postgres -- psql` 执行）。
- **agent op 全链路（2026-09-23 第十八批 §16.5）**：`exec` 创建即发出 claim 通知、`upgrade` 审批通过后同样（`cmd/hub/agentop_payload_assembler.go` 在 claim 时组装 payload；kubeconfig-access 环境在此解密凭据下发），runner 经 HTTP claim 领取（Kind=`agent_op`，coordination §2.6）、`internal/agentops` 在目标集群建 Job 执行、`agent_op_status/log` 回传；输出落 `agent_op_logs`，SSE = `GET /agent-ops/:id/stream`（重放+增量），轮询兜底 `GET /agent-ops/:id`。`install` **留守 queued**——经 enroll 对账完成（§9.9）。
- `internal/coordination/` 的分片队列（`ShardQueue` / `ShardSource` / `AttachWorkload`）当前未挂接到主路径，仅测试调用；阅读主链路时可跳过。

## 运行时配置（环境变量，`internal/config`）

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `DB_DSN` | `postgres://postgresql:postgresql%40123@localhost:5432/CMDB?sslmode=disable`（口令含 `@` 等保留字符须按 URL 编码，如 `%40`） | Postgres 连接串 |
| `HUB_ADDR` | `:8080` | 监听地址（部署态为 TLS：wss/https 同端口 8080；证书由 chart 经 `hub-tls` 注入 `TLSCertFile`/`TLSKeyFile`，未配置则回退明文） |
| `SDP_AUTH_MODE` | 未设置 | 显式鉴权模式，仅 `oidc`（未设置等价）。启动日志打印生效模式 |
| `KEYCLOAK_ISSUER` | **必填** | 认证恒开（fail-closed）：缺失即启动失败。须与 Keycloak 实际通告的 issuer **一字不差**（KC 26 通告短名 svc、剥默认端口） |
| `KEYCLOAK_REDIRECT_URI` | 空 | console OIDC 回调地址，交给 BFF session 层 |
| `KEYCLOAK_CLIENT_ID` / `KEYCLOAK_ADMIN_CLIENT_ID` / `KEYCLOAK_ADMIN_CLIENT_SECRET` | `sdp-console` / `sdp-backend` / **必填** | JWT `azp` 校验 / org 组预置 + BFF 登录 + 目录代理的 Admin API 凭据（secret 缺失即启动失败）；生产通道 = chart `auth.adminClientSecretRef`（Secret 注入） |
| `ARTIFACT_STORE_SIGN_SECRET` | **空（local 模式必填）** | local 驱动签名 URL 的 HMAC 密钥，独立于网关 per-target 凭据；空则 local 模式拒绝启动 |
| `HUB_AUDIT_LOG_RETENTION_DAYS` / `HUB_RUN_LOG_RETENTION_DAYS` / `HUB_ARTIFACT_VERSION_RETENTION` / `HUB_RETENTION_GC_BATCH` / `HUB_RETENTION_GC_INTERVAL` | `0` | 数据生命周期保留阈值与 GC 周期（秒），`0` = 关闭 |
| `HUB_RATE_LIMIT_RPS` / `HUB_RATE_LIMIT_BURST` / `HUB_CORS_ORIGINS` | `0` / `2*rps+1` / 空 | 认证接口限流与 CORS 白名单（逗号分隔），空/零 = 不启用 |
| `PACKAGE_VERSION_CONSOLE/HUB/RUNNER` | `dev` | 版本矩阵；集群内由 chart 的 `package-versions` ConfigMap 注入 |

> chart 通过 `artifact.signSecretKeyRef` 从 Secret 注入该密钥。不设置时 chart 用 `artifact.signSecret` 创建开发用 `hub-artifact-sign` Secret；生产应预建 Secret 并设置 `artifact.signSecretKeyRef.name` / `.key`，不在明文 values 中放生产密钥。

> `CREDENTIAL_ENCRYPTION_KEY` **不在** `internal/config` 的装配清单里：它由凭据编解码包 `internal/credentials/codec`（`codec.go`）直接读取，用于凭据 AES-GCM 信封加密；空 ⇒ 凭据明文落库（dev），32 字节 key ⇒ 加密。

## swaggo API 文档（`swagger/`）

`swagger/{docs.go,swagger.json,swagger.yaml}` 由 `swag init` 生成；但 **`docs.go` 是编译必需输入**（`cmd/hub/main.go` 空白导入该包注册 swagger spec，`/swagger/*any` 依赖它）。按「**编译/打包必需 → 入库**」的生成物规则（与 runner 的 controller-gen 产物 `zz_generated.deepcopy.go` 一致），这三个文件：

- **已入库**，`.gitignore` **不忽略**，`make clean` **默认不删**；
- 缺失时 `go build ./cmd/hub`、`go vet ./...`、`go test ./...` 会直接失败（新克隆 / CI / release 全挂）——为此 `make build` 加了前置检查，会给出可操作的提示而不是抛 `no required module provides package .../swagger`。

**再生成**（改了 handler 的 swagger 注解后）：

```bash
make swagger-sync
```

注意：注解里的类型引用走 swag 注册表的**短包名键**（如 `service.CreateTokenInput`）——本仓有十几个同名 `package service`，别名（`permsvc.X`）与完整 import path 两种写法 swag 都解析不到，会报 `cannot find type definition`；类型名跨包唯一时短名引用即为正确写法。

生成物独立放在 `swagger/` 而非 `docs/`：`ci.yml` 的 `paths-ignore: ['docs/**']` 只跳过纯设计文档提交，改注解后同步的生成物会正常触发 CI。生成后连同 `swagger/` 一起提交 —— 它是**入库的构建输入**，不是可丢弃产物。裁决依据见 `software-distribution-platform-docs/BUILD-ARTIFACTS.md` 附 C（F-1 双向钢人论证）。

## 设计文档

本组件的设计文档（领域模型、执行架构、Backlog、下发队列 ADR、用户故事等）已统一收敛到独立的 [`software-distribution-platform-docs`](https://github.com/rouroumaibing/software-distribution-platform-docs) 仓库（单一真源），设计文档正文不在本仓库存放。

- 领域 / 数据模型：[`shared/DATA-MODEL.md`](https://github.com/rouroumaibing/software-distribution-platform-docs/blob/main/shared/DATA-MODEL.md)
- 内置执行架构：[`hub/features/exec-architecture.md`](https://github.com/rouroumaibing/software-distribution-platform-docs/blob/main/hub/features/exec-architecture.md)
- 实现 Backlog（B-01~B-21 / C-01~C-13）：[`hub/STORY-BACKLOG.md`](https://github.com/rouroumaibing/software-distribution-platform-docs/blob/main/hub/STORY-BACKLOG.md)
- 下发持久队列 ADR：[`shared/ADR-dispatch-durable-queue.md`](https://github.com/rouroumaibing/software-distribution-platform-docs/blob/main/shared/ADR-dispatch-durable-queue.md)
- 跨组件对齐（整体目标 / 授权模型 G7 / 执行模型）：见 docs 仓库 [`README.md` §5](https://github.com/rouroumaibing/software-distribution-platform-docs/blob/main/README.md)

> 本仓库 `docs/design/README.md` 仅保留一个指针，指向上述统一文档库；设计文档的修改请在 docs 仓库进行。
>
> 分工：**手写文档 → docs 仓**（单一真源，本仓只留指针）；**编译必需的生成物 → 留在本仓并入库**
> （`swagger/` 下的 `docs.go` / `swagger.json` / `swagger.yaml` 是 swaggo 生成的 API 文档，非设计文档，
> 被 `cmd/hub/main.go` 按 Go import 路径引用，**不能**挪到 `output/`。详见上方「swaggo API 文档」一节）。
