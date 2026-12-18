# 附录 A：起名过程

## A.1 照 git 的路子起

### git 的名字

git 没有正式全称。2005 年 Linus Torvalds 用了英国俚语 "git"（讨厌鬼、蠢货），自嘲说"我所有项目都用自己命名，先是 Linux，现在是 git"。它最早的说明文件里写了几种解释，其中一条是：**随便挑的三个字母，念得出来，而且没被常用的 Unix 命令占用**。另外几条是玩笑，比如好用时叫 global information tracker，坏了时骂它一句。

所以起名的标准是：**三个字母、念出来就是一个词、不和电脑自带命令撞、没有知名同名开发工具，再配一个讲得通的全称。**

## A.2 定下来的：hum = Hosted Unified Mainline

| 字母 | 词 | 意思 | 对应平台的哪一点 |
|---|---|---|---|
| H | Hosted | 托管在服务端 | 代码和文档只在服务端放一份，不用克隆 |
| U | Unified | 统一的一份 | 人和很多 agent 往同一份里写 |
| M | Mainline | 主线 | 改动按"线"（主线、发布线）一条条编号往下记 |

- **好念好记**：一个音节（念"憨姆"），和 git 一样三个字母，手指一下敲完。
- **一句话讲清和 git 的不同**：哼歌不用先抄谱、不用排练，张口就来。git 要先克隆、配仓，hum 打开就读、就写。hum 也有"机器顺畅运转时的嗡嗡声"的意思，对应它一直开着、很多 agent 同时往里写。

## A.3 一路查过、排除掉的

下面的"撞名"都是这次网上搜到的，不是凭印象。

| 名字 | 想法 | 查到什么 | 结论 |
|---|---|---|---|
| Quire | 合唱团的古写法 / 一叠书页 | 盖蒂博物馆的开源出版工具；商用任务管理软件 quire.io | 撞 |
| Folio | 页码 / 对开大书 | 知名开源图书馆系统 FOLIO；还有同名 PDF 阅读器 | 撞 |
| Stave | 五线谱的谱表 | 有个同名 Go 构建工具（从 mage 改出来的），命令会撞 | 小撞 |
| Cantus | 拉丁语"歌"，取 cantus firmus（定旋律） | 只有研究圣咏的数据库 | 没撞，但难记 |
| Lectern | 讲经台 | 两个很小的项目 | 没撞，但太长 |
| arc、cue、ink、air | — | arc 是老牌代码评审工具 Phabricator 的命令；cue 是一门配置语言；ink 是很火的命令行界面库；air 是 Go 圈常用的热重载工具 | 撞 |
| zed、fig、elm、hex、oak、yew | — | 都是有名的编辑器、语言或框架 | 撞 |
| jot | 随手记一笔 | macOS 自带同名命令 | 撞 |
| nib | 笔尖 | 几个小项目；写 Mac 应用的人会想到苹果的 .nib 界面文件 | 易混 |
| vox | 拉丁语"声音" | 有个做语音 agent 的商用命令行就叫 vox，还有同名编程语言 | 撞 |
| edo | Edit Directly Online | 已有同名命令行，也是代码管理工具（edo init / commit） | 撞 |
| uma | Unified Mainline for Agents | 没有大项目，但和国内前端常用的 umi 框架只差一个字母 | 易混 |
| lar | Live Agent Repository（古罗马家神） | 常见环境里已经装了以 lar 开头的命令，敲 lar 按 Tab 会补全成别的 | 不用 |
| ore | One Repository for Everyone（矿石） | 被加密货币挖矿工具占了 | 撞 |
| liv | Live Integrated Versioning | 和同类项目 Lit 只差一个字母 | 不用 |
| hum | Hosted Unified Mainline | 只有很小的同名：一个 .NET 小工具、一门 Rust 写的记谱语言、npm 上一个小命令行 hum-cli | 定了 |

**还没查的**：域名（比如 hum.dev、gethum.dev 有没有人注册）；美国和中国商标库里软件类有没有登记过 hum；npm 上 hum-cli 的活跃度（它也是"看着工作区、给出可审阅的修改建议"，和 AI 写代码沾一点边）。

# 附录 B：Lit 是什么、学什么

## B.1 Lit 是什么

Rust 写的版本管理工具，仓库在 [nervosys/Lit](https://github.com/nervosys/Lit)，包名 litvc，最新版 1.6.0（2026-08-06）。它自称"为 AI agent 优先、人其次设计的完整 git 替代品"。下面写的都是它文档自己说的，我没跑过，也没看到有谁在用它。

> **许可证是 AGPL-3.0**（另外卖商用许可）。这种许可证要求：用了它的代码，整个项目也要按同样条款开源。所以 hum 只借思路，一行代码都别抄。

| 对比项 | git | Lit | hum |
|---|---|---|---|
| 代码放哪 | 每人本机一份完整副本 | 还是每人本机一份（`.lit/` 目录），可以起服务端同步 | 只在服务端放一份，不克隆 |
| 给谁用 | 人 | agent 优先，人其次 | agent 和人 |
| 命令行输出 | 给人看的文字 | 默认 JSON，加 `-H` 给人看 | 打算默认 JSON（学它） |
| 冲突 | 文件里插 `<<<<<<<` 冲突标记 | 结构化数据 | 合入被拒时返回结构化冲突（学它） |
| 多个 agent 同时改 | 各改各的，最后合 | 文件"租约"：一个 agent 锁住文件一段时间 | 只提示"别的草稿也在改"，不拦人 |
| 一项工作 | 分支 → 合并请求 → 合并 | "意图"：先声明范围，可以层层套，合回去时选怎么合 | 草稿，可以叠草稿、子草稿合进父草稿 |
| 权限 | 只有整仓读写 | 每个 agent 一张角色卡，按路径给权限、分信任等级 | 按目录给权限，访问钥匙带路径范围 |
| 和 git 互通 | — | 能导入、导出 | 能导入；导出时同样的历史每次导出都一模一样 |
| 许可证 | GPL-2.0 | AGPL-3.0 + 商用 | 建议 Apache-2.0 |

## B.2 值得学的 6 件

| # | Lit 的做法 | hum 怎么用 |
|---|---|---|
| 1 | 命令行默认输出 JSON；从不弹交互提问（密码从环境变量或文件读）；能从标准输入一次塞一批命令（每行一条 JSON） | hum 的主要用户是 agent，也默认 JSON，`-H` 给人看。要确认、要密码的地方一律改成参数或环境变量 |
| 2 | 报错带固定的错误码（比如 `MERGE_CONFLICT`），再附一句"建议怎么办" | 每个错误码附一条能照抄的下一步命令。比如合入被拒时，直接给出"先拉最新再交"的那条命令 |
| 3 | 合并冲突是结构化数据，用 `resolve --strategy` 选解决方式 | 合入被拒时返回冲突对象：哪个文件、哪几行、原来是什么、两边各改成了什么。agent 照着解决，再调"按某种方式解决"的接口 |
| 4 | 自带 MCP 服务（MCP 是 agent 调外部工具的通用协议），30 个工具 | hum 服务端直接提供 MCP，云端沙箱这类没有命令行的 agent 也能读写 |
| 5 | "意图"先声明要改哪些路径；意图可以套意图；合回去时选压成一次、变基，还是保留每一步 | hum 开草稿时也先声明路径范围，一开工就能查权限、自动出"别的草稿也在改这个文件"的提示、提前预判冲突。子草稿合进父草稿的设计已经有了，再加"合入时压不压成一次"的选项 |
| 6 | 每种内容有自己的合并方式：只往后追加、整份替换、按结构合等 | 按路径配合并方式，比做语法树合并（v0.8）便宜得多。比如 `CHANGELOG.md` 两边的新增都追加；锁文件冲突时不合，按依赖清单重新生成；生成出来的文件直接重新生成 |

## B.3 可以顺手做的 2 件

- **改不了的操作记录**：每条记录带上前一条的哈希，串成一条链，事后有人改了中间某条能查出来（Lit 用的是带密钥的哈希 HMAC-SHA256）。hum 本来就有操作记录表，多一列就够。
- **每个 agent 一张角色卡**：写明能读写哪些路径、能不能自己合入。hum 的访问钥匙里直接带路径范围和能做的操作，给 agent 的权限只给到够用。

## B.4 别学的 3 件

| Lit 的做法 | 为什么别学 |
|---|---|
| 文件"租约"是硬锁，过期时间以秒计 | agent 中途挂了，锁就卡住别人，到期前谁也动不了。hum 定的"只提示、不拦人"更对，只借它"提示带过期时间"这一点 |
| 铺得很大：号称 100 种内容类型（CAD 图纸、芯片电路图、数据库都算）、抗量子加密、去中心化身份、U 盘传输、数据中心分片、65 条以上命令 | 它自己的文档里，命令数一处写 67、一处写 65 以上；测试的分项加起来是 419，总数写的是 424；只有 43% 的接口写了说明。一个人周末做，hum 的命令保持十来个，先把核心做扎实 |
| 加密模式下，所有分支名放进同一个加密文件 | 它自己承认：这样两个人同时改不同的分支也可能互相覆盖 |

# 附录 C：为什么用 Go，而不是 Rust

下面是和 Rust 比过的结果：结论是 Go。

## C.1 四个理由

**1. hum 主要是服务端，忙的是等数据库和存储**

主要工作是查 PG、读写对象存储、处理 HTTP 请求，CPU 大多在等这些返回。合并文本是算力活，但每次只算一两个文件。Rust 跑得快的优势在这里用不上。

代码托管类的服务端多是 Go 写的：GitLab 的 git 服务 Gitaly、Gitea、Soft Serve。

**2. 编译快，周末节奏顺**

Go 改完几秒就编好；Rust 项目稍大，每次要等几十秒。agent 一天改、编、测几百轮，这个差距会一直累积。

**3. 一个人审 agent 写的代码更省力**

Go 写法少，读起来直白，一眼能看出写错没有。Rust 的生命周期（编译器管内存用的规则）、异步写法，agent 写出来能编过，人审起来要费劲得多。合入那一行比对、彻底删除这类不能出错的地方，审得动比写得快重要。

**4. 要的轮子两边都有**

没有哪样只有 Rust 才有，见下表。

| 要的东西 | Go | Rust |
|---|---|---|
| 和 git 互相导入导出 | go-git | gitoxide |
| 读写 PG | pgx | sqlx |
| 对象存储客户端 | 有 | 有 |
| 打包部署 | 一个二进制文件 | 一个二进制文件 |

## C.2 什么情况下该选 Rust

- **决定直接 fork CarterT27/scion**。它是 Rust 写的、Apache-2.0 许可。但它约 12.9 万行，是 agent 一天生成的，没在生产跑过，存储还绑着 CockroachDB。一个人周末审它，比自己写还累，所以仍然不建议 fork。它的规格书（约 1,800 行，不绑语言）和 90 组合并标准答案照样拿来当验收用例，这和用什么语言无关。
- **以后要做重本机的客户端**。比如把仓库挂成一个虚拟文件夹，打开哪个文件才下载哪个（按需检出）。这部分可以单独用 Rust 写。服务端和客户端之间只走 HTTP 接口，两边不必同一种语言。

顺便：社区里照 Scion 做的几个实现（CarterT27/scion、openscion、Lit、已归档的 mega）都是 Rust。如果以后希望这些圈子的人来参与，Rust 更有吸引力。这一条算 Rust 的加分，但抵不过上面三条。

## C.3 开源许可证

建议 hum 用 **Apache-2.0**：要用 CarterT27/scion 的规格书和测试用例，它是 Apache-2.0，hum 用同一个最省事，保留它的版权声明、注明改了什么就行。Lit 是 AGPL，不管 hum 用什么许可，都只能借思路。

# 附录 D：来源

- [litvc 1.6.0（docs.rs）](https://docs.rs/crate/litvc/latest)、[nervosys/Lit](https://github.com/nervosys/Lit)
- [thegetty/quire](https://github.com/thegetty/quire)、[quire.io](https://quire.io/apps/github)
- [FOLIO](https://en.wikipedia.org/wiki/FOLIO_(library_services_platform))
- [yaklabco/stave](https://github.com/yaklabco/stave)
- [CantusDB](https://github.com/DDMAL/CantusDB)
- [hum（NuGet）](https://www.nuget.org/packages/hum)、[hum（Rust）](https://docs.rs/crate/hum/latest/source/src/bin.rs)、[hum-cli（npm）](https://www.pkgstats.com/pkg:hum-cli)
- [@vox-ai/cli](https://unpkg.com/@vox-ai/cli-darwin-x64@0.1.0-beta.45/README.md)、[nib](https://bbalduzz.github.io/nib/cli)、[endevor-cli（edo）](https://github.com/dankox/endevor-cli)、[umi](https://umijs.org/en-US/docs/api/commands)、[ore-cli](https://github.com/HardhatChad/ore-cli)
- Anthropic 工程博客《Redesigning source control at Anthropic》（2026-10-13），Scion 的公开介绍
- [CarterT27/scion](https://github.com/CarterT27/scion)、openscion、mega：社区里照 Scion 做的几个公开实现
