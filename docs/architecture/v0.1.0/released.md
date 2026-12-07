---
document_type: released_architecture
release: v0.1.0
source_commit: 5ca1826419b9365516036da83948c2a01e51159c
released_on: 2026-12-03
documented_on: 2026-12-07
---

# v0.1.0 发布架构

这份快照根据发布说明和标签源码补录，以 12 月 7 日统一的四面术语描述 12 月 3 日发布的能力。经客户验证的范围是 #30 集成基线。发布前另接收 #74 账本身份比较修复，使用工程回归验证。[发布说明](https://github.com/chaosxingxc-orion/agent-hub-alpha/releases/tag/v0.1.0) · [版本源码](https://github.com/chaosxingxc-orion/agent-hub-alpha/tree/5ca1826419b9365516036da83948c2a01e51159c)

## 组件和控制权

| 交接 | 输入与输出 | 谁可以改变什么 |
| --- | --- | --- |
| 开发面 → 管理面 | WorkSwarm 基于能力目录生成候选图。用户查看能力选择、图版本及摘要，提交批准。 | 编排可改变候选图。批准后任务绑定获准图，Builder 受控节点的发布验收覆盖单轮绑定。 |
| 管理与跨面控制 → 运行面 | Go 服务保存获准计划和任务状态。宿主通过执行租约接收任务，按契约提交判断、节点产物与动作请求。 | Go 校验租约和提交身份，记录正式产物。Java Graph 是已获准图的唯一执行推进者。 |
| 运行面内部 | Java 编排器按获准图调用专业节点。Bus 模式经 RDC 发现能力和实例，经 Gateway DIRECT 对接独立 Runtime 的 A2A 接口。 | Runtime 执行专业任务。授信模拟场景的资料、分析、写作三类服务承接五个远程节点，规则判断和关联方 Loop Forest 在 Java 宿主内执行。 |
| 运行面 → 运维面及用户 | Go 根据调用记录、产物、远程任务号和回执生成视图。WorkSwarm 展示进度、通信及内容，操作员可请求核对。 | 视图读取持久记录，外部效果以提供方的回执核对。宿主重启后复用已完成节点，持有远端任务号的未完成节点查询原任务。 |

[标签内的部署与恢复契约](https://github.com/chaosxingxc-orion/agent-hub-alpha/blob/5ca1826419b9365516036da83948c2a01e51159c/agent-festival/go/cmd/credit-demo/deploy/README.md) · [总线联验记录与环境版本](https://github.com/chaosxingxc-orion/agent-hub-alpha/blob/5ca1826419b9365516036da83948c2a01e51159c/agent-festival/docs/issue16-agent-bus-results.md)

## 一次任务怎样走通

1. 用户在 WorkSwarm 检查候选图并发起批准。Go 的 `/api/approve` 接收批准，`/api/graph` 提供任务及图的视图。
2. Java 宿主通过 `/exec/lease` 获取任务，在获准图内推进。节点通过 `/exec/step/get` 读取已有结果，经本地组件或远程专家完成工作后通过 `/exec/step/put` 提交产物。远端发送与查询分别使用 `SendMessage` 和 `GetTask`。
3. 判断和请求生效分别进入 `/exec/judgment` 和 `/exec/effect`。在授信场景中，业务 API 的回执说明银行侧观察到的结果。模型输出、图到达终点和银行回执分别表达三种事实。
4. 专家调用受理后若连接中断，运行页可经 `/api/resume` 发起核对。发布基线的 Bus 恢复场景按原远端任务号查询。若上游 Gateway 或 Runtime 重启后丢失内存任务，系统可能持续等待人工核对。该证据适用于专业 Agent 调用链；默认授信银行派发的错误分类和结果未知处理另行验收。

[标签内的 HTTP 入口](https://github.com/chaosxingxc-orion/agent-hub-alpha/blob/5ca1826419b9365516036da83948c2a01e51159c/agent-festival/go/cmd/credit-demo/web.go)

## 验收边界

| 可以引用的结论 | 证据与边界 |
| --- | --- |
| 授信模拟材料上的多智能体协作与部分恢复 | 总线联验在绑定版本上记录了五次远程节点执行。杀掉宿主后恢复原图，已完成的 intake 产物保持原 ID 和摘要。上游任务存储的持久性须单独核对。 |
| 发布树可通过组件与账本回归 | 发布记录列出 Go 核心 21 个包、独立授信 Demo、Python 账本 9 个正例和 36 个负例。#74 另有七组 Go/Python 同输入对照。 |
| 可复查的年报样例 | 标签中包含固定来源、八项指标参考答案和反例。普通年报 D2 的批准前展示及对应获准记录在发布时仍待接收。 |
| S1 + S2 的架构位置 | Jev/S1 的类型化判断属于总体设计。此版本的客户演示范围不含真实 S1 模型验收。完整 Java SDK 和企业生产级保证仍是工程目标。 |

[固定年报材料](https://github.com/chaosxingxc-orion/agent-hub-alpha/blob/5ca1826419b9365516036da83948c2a01e51159c/demo/annual-report/README.md) · [以此发布为基线的下一版规划](next.md)
