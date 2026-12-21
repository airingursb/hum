# genrepo 验收口径

运行前准备一个专用测试仓、管理员钥匙和已启动的 humd。所有内容均为合成数据，规模由命令行参数指定。

第 19 条默认比较 300 和 3000 个子目录，保留「写一个文件并合入」和「列目录首页」的 p99 检查，并增加 `19.list.full`：完整分页列出整个目录的总耗时除以实际返回的条目数，再比较大目录和小目录的每条目耗时。三个比值都必须不超过 `--threshold`（默认 1.5），`19.count` 另行确认没有漏条目。报告表格列出两档的总耗时、条目数、页数和 ms/entry；JSON 对应 `full_list_ms_per_entry` 和 `full_list_per_entry_ratio`。没有条目或有效耗时不能通过。

第 19 条三个 1.5 倍判定都面向真实规模（300 和 3000 个子目录）。小规模运行只验证测量和报告机制，不能说明扩展性。整页计时取 `--full-list-runs` 次（至少 1 次，0 或负数直接报参数错误）的中位总耗时。只要任一档的中位总耗时低于 `--full-list-min-ms`（默认 20ms），比值就主要由固定开销和抖动决定，所以 `19.list.full` 判 SKIPPED 而不是 FAIL；detail 写明两档总耗时、下限和实测比值。两档都达到下限时才按 `--threshold` 判定。

`19.list.full` 仍是必需检查，与 `Report.Finish()` 的「必需检查跳过不算通过」一致：跳过时报告 FAIL，除非指定 `--allow-skip`。这时报告首行会标明「不是完整验收」。正式验收加 `--acceptance`，`--small` 小于 300、`--large` 小于 3000 或同时指定 `--allow-skip` 时，会在连接服务端前被拒绝。因此验收运行中，真实规模必须实际达到下限，`19.list.full` 才能通过。如果真实规模的小档整页太快、触发了下限，可以调小 `--full-page-limit` 增加页数，也可以在确认机器足够稳定后调低 `--full-list-min-ms`。不允许用 `--allow-skip` 绕过。

```sh
go run ./tools/genrepo flat --repo demo --acceptance --samples 300
```

机制试跑示例：`--small 10 --large 40 --allow-skip`。仓内集成测试用远超实际耗时的 `--full-list-min-ms`，固定让 `19.list.full` 走 SKIPPED，结果不受机器快慢影响。阈值边界和下限边界由单元测试覆盖。

第 20 条 `--duration` 默认 30 分钟。正式验收加 `--acceptance`，显式指定的时长不足 30 分钟或同时指定 `--allow-skip` 会在连接服务端前被拒绝；实际写入时长仍由 `20.duration` 检查。必需检查被跳过会导致报告 FAIL，报告首行列出跳过项。

```sh
go run ./tools/genrepo soak --repo demo --acceptance --pg-dsn "$HUM_PG_DSN"
```

机制试跑可以指定 `--duration 30s --allow-skip`，报告首行会标明跳过项和「不是完整验收」。它不代表第 20 条通过。

小规模集成测试用初始追加文件头的字节数设置 `--append-max-bytes`，使首个成功追加就能覆盖轮转，避免短时运行受到机器负载影响。另有逐次驱动的边界用例，确认低于阈值不轮转、超过阈值后轮转且追加行保留。
