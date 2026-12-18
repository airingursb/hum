# hum 设计稿

hum（Hosted Unified Mainline，托管统一主线）是给 agent 用的版本化文件库，代码和文档都能放。这个目录是它的设计稿，一节一个文件，先看 [00-overview.md](00-overview.md) 的结论。

节号和小节号是固定的：仓里 `docs/DECISIONS.md`、`docs/errors.md`、`api/openapi.yaml`、`internal/` 的注释都按「第 6.13 节」「第 7.4 节」「第 19.7 节」这样引用。删掉的小节编号留空，不往前挪。

设计稿写的是终态设计，比 v0.1 大。v0.1 的接口、表结构、错误码以契约文件为准：`api/openapi.yaml`、`migrations/0001_init.sql`、`docs/errors.md`；各节没对齐的地方怎么定，见 `docs/DECISIONS.md`。

## 目录

- [hum：完整方案（结论）](00-overview.md)
- [一、hum 是什么](01-what-is-hum.md)（1.8 节公开版没有）
- [二、为什么要做](02-why.md)
- [三、和 git 比](03-vs-git.md)
- [四、总体架构](04-architecture.md)
- [五、核心概念和命名空间](05-concepts.md)
- [六、数据模型](06-data-model.md)
- [七、写入：草稿与合入](07-write-path.md)
- [八、读取与缓存](08-read-path.md)
- [九、接口 v1](09-api-v1.md)
- [十、客户端 hum](10-cli.md)
- [十一、用户动线](11-user-flows.md)
- [十二、git 桥：导入、导出、从别的平台搬过来](12-git-bridge.md)
- [十三、身份、权限、保密级别与审计](13-auth-and-audit.md)
- [十四、评审、检查与发布](14-review-and-release.md)
- [十五、事件和对接件](15-events-and-adapters.md)
- [十六、可靠性与运维](16-operations.md)
- [十七、测试与验收](17-testing.md)
- [十八、开源](18-open-source.md)（18.5 节公开版没有）
- [十九、这个周末：v0.1](19-v0.1-weekend.md)
- [二十、v0.1 之后的路线和接入方接入](20-roadmap.md)（20.4 节公开版没有）
- [二十一、风险和应对](21-risks.md)（21.3 节公开版没有）
- [二十二、另一个 agent 的分析：逐条结论](22-critique.md)
- [二十三、待定的问题](23-open-questions.md)（23.1 节、第 1～3 行和第 23 行公开版没有）
- [附录：起名过程、Lit、为什么用 Go、来源](24-appendix.md)

公开版没有的小节，原来只和这份设计诞生时的内部背景有关，对开发 hum 没有用处，所以去掉了。

## 几个约定

- 例子里的接入方、仓名、路径、人名都是虚构的（比如知识库仓 `/kb/`、代码仓 `/app/`、`user:alice`）。
- 「接入方」指部署 hum、把自己的仓搬上来的团队；「对接件」是接入方自己写的、把它的登录、通知、构建接到 hum 上的程序（第 1.6 节、第十五节）。
- 标「初值」「建议」「待定」的地方还没最终定，待定的问题汇总在第二十三节。
- 图用 mermaid 画，GitHub 上能直接看。
