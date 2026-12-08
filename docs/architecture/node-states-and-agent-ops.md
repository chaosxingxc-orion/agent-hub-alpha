---
status: proposed
hub_baseline: a0a96e72d3417ca5b744c637c993ae71a9be1dd2
upstream_repository: openJiuwen/agent-solution
project_fork: xingchao_ml/agent-solution
upstream_commit: 2833fff1bd83c333070e59acc85b8df2e3cc4339
upstream_path: common/agent-ops
---

# 接入节点的状态与 Agent Ops 的复用边界

年报指标抽取请求已发出，承接实例开始排空，调用方没收到结果。此时可以同时看到「年报等待回执」「抽取调用结果未知」「实例正在排空」。三句话都成立。界面应能分别解释它们的对象、来源和更新时间。

[项目 fork](https://gitcode.com/xingchao_ml/agent-solution) · [本次复核的 Agent Ops 源码](https://gitcode.com/openJiuwen/agent-solution/tree/2833fff1bd83c333070e59acc85b8df2e3cc4339/common/agent-ops)。fork 覆盖完整 agent-solution，Hub 通过固定提交引用相关模块。这里记录下一版设计；发布基线依赖继续以各版本的构建锁文件为准。

## 上游已经定义了什么

| 对象 | 源码中的语义 | Hub 的消费方式 |
| --- | --- | --- |
| 评测样本的业务结果 | 可选的 `task_status` 取 `succeeded / failed / unknown`。LiteFuse 导入器能从任一 span 报错、根 span 结束等条件推导它。评测作业和优化作业另有自己的运行状态。 | 向评测导出时，从已核验的任务终态投影并保留来源；导入样本的推断用于分析，不能推进正在执行的 Graph。[样本契约][sample] · [导入逻辑][normalizer] · [优化作业][jobs] |
| 单次观测 | span 有 `ok / error / unset / unknown`；后端 Trace 列表区分 `finish / error / unknown`。trace、span、session、request 和 execution 有各自的标识。 | 通过相关 ID 展示诊断和耗时。缺少关联时保留缺口。[规范模型][models] · [Trace 用例][trace] |
| 服务表现与数据质量 | 按时间窗、成功率、P95 和最少样本数产生 `healthy / attention`，另有 `unconfigured / no_samples / insufficient_samples / incomplete / query_failed`。数据覆盖和新鲜度各有字段。物理实例的 `InstanceHint` 来源于观测属性。 | 运维面复用健康解释、观测时间和样本数。没有流量的新实例可以没有样本；这一事实不足以宣告其下线。[健康规则][health] · [覆盖与新鲜度][quality] · [实例提示][identity] |
| 注册与实例接单 | 同仓 **Agent Bus/RDC** 提供卡片注册状态、实例生命周期、实例有效健康及部署就绪度。Agent Ops 自身的 `/healthz` 用于说明观测 API 可响应。 | 发现和准入读取 RDC 与部署提供方，观测接口可用只影响查数能力。[RDC 模型][rdc] · [观测服务探针][probe] |

**核对到一个直接影响展示的反例。** 在固定提交执行 `node tests/unit/frontend_trace_status_text.cjs`（工作目录 `common/agent-ops`），上游测试通过；其中明确断言前端辅助函数对 `unknown`、`timeout` 和空状态显示“成功”。Hub 展示业务进度时应读取带对象类型的原始状态，用独立文案显示“待核对”。这是该函数的实测范围。[前端用例][ui]

## 下一版最小状态契约（提案）

以下是接入层的规范化读视图。适配层保留当前接口的原始状态与引用，按具体场景映射。现有 Demo 的 `Run`、`StepRec`、`RemoteCall` 及其观察记录继续作为接入起点。[Hub 任务与节点记录][hubrun] · [远端调用与提交][hubcall]

| 层与身份 | 建议状态或维度 | 写入与转换依据 |
| --- | --- | --- |
| 业务任务，按作用域和 Hub 任务号关联获准图版本/摘要 | `QUEUED → RUNNING ⇄ WAITING`；正式结局为 `SUCCEEDED / FAILED / CANCELLED`。等待原因单列人工核验、等待远端回执、撤权或对账。 | 控制模块依据获准图及持久事实记录转换，Java Graph 推进获准步骤。只有所需节点、门禁与交付条件均满足才投影成功。撤权进入等待重新确认；取消须取得适用契约要求的确认。 |
| 逻辑节点，按任务、获准图版本、节点路径、循环路径标识 | `PENDING / RUNNING / WAITING / SUCCEEDED / FAILED / SKIPPED`。复用记录原产物和来源尝试。 | 节点成功要求有归属一致的正式产物或回执；跳过要求获准图的分支依据。一次调用失败后，节点是否失败由节点的重试与结束规则决定。 |
| 一次远端调用，按节点、尝试号、原请求号关联远端任务号及上下文 | 沿用 Demo 的 `dispatching / waiting / unknown / completed / failed`。外部业务请求另保留其稳定身份和提供方回执。 | 发出后响应丢失进 `unknown`。仅按原身份查询；收到匹配的确定结果再提交。查询超时保持待核对。相同产物重复回执只读取原结果，身份或摘要冲突交对账。 |
| 节点服务与物理实例，按租户、能力/版本、实例 ID 标识 | 卡片 `PENDING / REGISTERED / REMOVED`；实例生命周期 `PENDING / ACTIVE / DRAINING / REMOVED`；部署就绪度 `READY / TERMINATING`；有效健康 `HEALTHY / DEGRADED / UNHEALTHY / UNKNOWN`。 | 原值来自 RDC 与部署发现。对新派发，建议要求卡片已注册、实例活跃且就绪、能力版本匹配、健康符合管理面策略，再检查当前授权。降级接单需显式策略。实例排空后停止新派发，已受理请求沿原请求号核对。 |

交接时记录对象类型与 ID、原始状态、规范状态、原因、来源、观测时间，以及源端支持的序号或版本。跨层通过关联字段连接，尤其要区分 Hub 任务号、远端 A2A 任务号和 Trace ID。重复事件幂等消费，晚到的观察只补充审计。已有正式结果的更正经过关联修订；单条晚到事件不覆盖终态。实例发现若缺失或过期，记录新鲜度并重新发现。实例重建不能凭相同服务名称认领旧请求。

## 接收用例

| 输入事实 | 要检查的结果 |
| --- | --- |
| 抽取实例已接单后开始排空，同时收不到回执 | 屏幕分别显示任务等待、调用未知、实例排空。新任务避免该实例；原任务只查询，新增外部提交为零。 |
| Trace 已结束，年报仍缺获准图要求的人工核验回执 | 运维页可展示 Trace 结束；业务页保持等待。收到绑定同一任务与图的有效核验回执后才可继续。 |
| 新实例已注册且就绪，Agent Ops 尚无样本 | 原样展示 RDC 就绪度与健康规则的 `no_samples`。是否接新单由准入契约决定。 |
| 替换实例上报同名服务；旧回调重复、倒序或带另一任务的产物 | 只接收原请求和绑定相符的正式结果。重复不新增；冲突进对账，既有结果可审计。 |

首轮接入可先在一个年报抽取节点展示三层视图及调用明细。联验需记录实际部署的 RDC、Runtime 和 Agent Ops 版本，覆盖表中四例，再决定是否把设计列入发布架构。本次复核范围是固定源码与前端状态用例；运行时适配、真实联调及效果验收仍在规划阶段。

[sample]: https://gitcode.com/openJiuwen/agent-solution/blob/2833fff1bd83c333070e59acc85b8df2e3cc4339/common/agent-ops/src/agent_observe/domain/evaluation/import_contract.py
[normalizer]: https://gitcode.com/openJiuwen/agent-solution/blob/2833fff1bd83c333070e59acc85b8df2e3cc4339/common/agent-ops/src/agent_observe/infrastructure/evaluation/normalization/litefuse_v1.py
[jobs]: https://gitcode.com/openJiuwen/agent-solution/blob/2833fff1bd83c333070e59acc85b8df2e3cc4339/common/agent-ops/src/agent_observe/domain/optimize/jobs.py
[models]: https://gitcode.com/openJiuwen/agent-solution/blob/2833fff1bd83c333070e59acc85b8df2e3cc4339/common/agent-ops/src/agent_observe/domain/models.py
[health]: https://gitcode.com/openJiuwen/agent-solution/blob/2833fff1bd83c333070e59acc85b8df2e3cc4339/common/agent-ops/src/agent_observe/domain/health.py
[quality]: https://gitcode.com/openJiuwen/agent-solution/blob/2833fff1bd83c333070e59acc85b8df2e3cc4339/common/agent-ops/src/agent_observe/domain/states.py
[identity]: https://gitcode.com/openJiuwen/agent-solution/blob/2833fff1bd83c333070e59acc85b8df2e3cc4339/common/agent-ops/src/agent_observe/domain/identity.py
[probe]: https://gitcode.com/openJiuwen/agent-solution/blob/2833fff1bd83c333070e59acc85b8df2e3cc4339/common/agent-ops/src/agent_observe/api/routes/compat/health.py
[trace]: https://gitcode.com/openJiuwen/agent-solution/blob/2833fff1bd83c333070e59acc85b8df2e3cc4339/common/agent-ops/tests/unit/agent_observability/test_trace_status.py
[ui]: https://gitcode.com/openJiuwen/agent-solution/blob/2833fff1bd83c333070e59acc85b8df2e3cc4339/common/agent-ops/tests/unit/frontend_trace_status_text.cjs
[rdc]: https://gitcode.com/openJiuwen/agent-solution/tree/2833fff1bd83c333070e59acc85b8df2e3cc4339/common/agent-bus/registry-discovery-center/src/main/java/com/openjiuwen/rdc/model
[hubrun]: https://github.com/chaosxingxc-orion/agent-hub-alpha/blob/a0a96e72d3417ca5b744c637c993ae71a9be1dd2/agent-festival/go/cmd/credit-demo/service.go
[hubcall]: https://github.com/chaosxingxc-orion/agent-hub-alpha/blob/a0a96e72d3417ca5b744c637c993ae71a9be1dd2/agent-festival/go/cmd/credit-demo/bus.go
