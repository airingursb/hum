# 用 docker compose 在一台机器上跑 hum

三个容器：

| 容器 | 是什么 | 数据放哪 |
|---|---|---|
| `humd` | hum 服务端（镜像里也带命令行 `hum`） | 不存数据 |
| `postgres` | PostgreSQL 16，放元数据：版本、草稿、钥匙、操作记录 | 卷 `pgdata` |
| `s3` | SeaweedFS，兼容 S3 接口的对象存储，放文件内容 | 卷 `s3data` |

为什么不是 MinIO：MinIO 社区版已经归档、不再发镜像（见 `docs/DECISIONS.md` 的 D39）。humd 只用标准 S3 接口，想换别的对象存储，改 `humd` 的 `HUM_S3_*` 变量、去掉 `s3` 容器就行。

## 起来

在仓库根目录：

```sh
cp deploy/.env.example deploy/.env      # 改里面的密码；只是本机试用可以跳过这步，全用默认值
docker compose -f deploy/docker-compose.yml up -d --build --wait
curl http://localhost:8080/readyz       # {"status":"ok",...,"pg":"ok","object_store":"ok"}
```

`--wait` 会等三个容器的健康检查都通过才返回。humd 启动时自己建表、自己在对象存储里建桶。

默认端口只绑定 `127.0.0.1`，humd 和 S3 分别映射为 `127.0.0.1:8080:8080`、`127.0.0.1:8333:8333`。本机的反向代理可以直接连这些端口。需要让其它机器直连时，在 `deploy/.env` 中设置：

```dotenv
HUM_BIND=0.0.0.0
HUM_PUBLIC_URL=https://hum.example.com
HUM_S3_PUBLIC_ENDPOINT=https://objects.example.com
```

`HUM_BIND=0.0.0.0` 会把两个端口都绑定到所有 IPv4 网卡；两个公开地址应指向客户端能访问的入口，对外使用时给 humd 和 S3 配 HTTPS 反向代理。

humd 的 `stop_grace_period` 设为 `30s`，覆盖 `HUM_SHUTDOWN_TIMEOUT` 默认的 `20s`，避免 compose 默认等 `10s` 就发 SIGKILL。

## 第一把钥匙和第一个仓

```sh
dc() { docker compose -f deploy/docker-compose.yml "$@"; }
dc exec humd humd bootstrap --principal user:me --author-name "Me" --author-email me@example.com
# 打出来的钥匙只显示这一次，存好
export HUM_KEY=<上面的钥匙>
dc exec -e HUM_KEY humd humd repo create demo
```

之后在本机用命令行 `hum`（`go build -o bin/ ./cmd/hum`）连 `http://localhost:8080`：

```sh
export HUM_SERVER=http://localhost:8080
export HUM_DRAFT=$(hum draft new "first" --paths /demo/ | jq -r .draft_id)
echo hello | hum write /demo/hello.txt --from -
hum submit
hum cat /demo/hello.txt
```

## 设置

都在 `deploy/.env`（compose 自动读），没写的用开发默认值：

`HUM_PG_PASSWORD`、`HUM_S3_SECRET_KEY` 各自运行一次 `openssl rand -hex 24` 生成。密码会直接插入 PostgreSQL DSN 和 SeaweedFS JSON 配置；hex 只含 `0-9`、`a-f`，无需额外转义或 URL 编码，也避免 base64 的 `/`、`+`、`=` 在 DSN 中造成解析问题。`HUM_MASTER_KEY` 需要 32 字节，仍用 `openssl rand -hex 32`。

| 变量 | 默认 | 说明 |
|---|---|---|
| `HUM_PG_PASSWORD` | `hum-dev-password` | PostgreSQL 密码 |
| `HUM_S3_ACCESS_KEY` / `HUM_S3_SECRET_KEY` | `hum` / `hum-dev-secret` | 对象存储的访问钥匙，两个容器共用 |
| `HUM_MASTER_KEY` | 空 | 32 字节（`openssl rand -hex 32`）。加密 webhook 密钥；空着就不发 webhook |
| `HUM_WEBHOOK_ALLOW_HTTP` | 空 | `true` 时 webhook 地址可以是 `http://`（本机试用）；默认只收 `https://` |
| `HUM_WEBHOOK_ALLOW_INTERNAL` | 空 | `true` 时 webhook 可以发到本机、内网、云上元数据这类内部地址；默认拒绝。和上一个分开配：本机试 http 不等于放开内网 |
| `HUM_PUBLIC_URL` | `http://localhost:8080` | 外面怎么访问 humd |
| `HUM_S3_PUBLIC_ENDPOINT` | `http://localhost:8333` | 大文件的下载链接指向这里，要让客户端能连到 |
| `HUM_BIND` | `127.0.0.1` | 两个映射端口的宿主机绑定地址；设 `0.0.0.0` 对所有 IPv4 网卡开放 |
| `HUM_PORT` / `HUM_S3_PORT` | `8080` / `8333` | 映射到本机的端口 |
| `HUM_RECLASSIFY` | `on` | 改了 `.hum/policy.yaml` 以后，把目录下的历史和草稿内容拷到新级别的后台作业。`off` 时这台实例不跑；读取照样按新级别判 |
| `HUM_RECLASSIFY_INTERVAL` | `30s` | 没有作业时多久查一次 |
| `HUM_GIT_COMMITTER_NAME` / `HUM_GIT_COMMITTER_EMAIL` | `hum` / `hum@localhost` | 导出到 git 的提交用的提交者 |
| `HUM_GIT_HOST` / `HUM_GIT_USERNAME` / `HUM_GIT_PASSWORD_FILE_HOST` | 空 | 导出推到 GitHub 用的 https 凭据，只发给 `HUM_GIT_HOST` 这一个主机。令牌放在一个单独的文件里（uid 65532 能读），`HUM_GIT_PASSWORD_FILE_HOST` 写它的路径；compose 把它挂成密钥文件，不进容器的环境变量。建议用只勾镜像仓、内容读写的细粒度令牌。从公开仓或服务器上的目录导入不用填 |

humd 的全部配置见 `cmd/humd/config.go` 开头。

## 自检

`deploy/smoke.sh` 从零起整套服务，发钥匙、建仓、写入、合入、重启 humd 后再读回来；再在容器里建一个小 git 仓导进 hum、改一笔、导出回去，核对导出是接在原来历史后面的快进；最后全部删掉（`KEEP=1` 留着不删）。

**不要在正式部署的机器上跑。** 收尾是 `docker compose down -v`，会删卷。脚本为此用单独的 compose 项目 `hum-smoke`（`HUM_SMOKE_PROJECT` 可改，设成正式部署用的 `hum` 会直接拒绝），只删它自己建的卷；端口默认 `18080`、`18333`（`HUM_SMOKE_PORT`、`HUM_SMOKE_S3_PORT`），不看 `deploy/.env` 里的 `HUM_PORT`、`HUM_S3_PORT`，免得和正式部署抢端口。但它仍会读 `deploy/.env` 的其它配置、在同一个 Docker 里起容器，所以只在开发机和 CI 上跑。

GitHub Actions 的 `compose smoke` 每次改到相关代码都跑它。

默认绑定 `127.0.0.1` 时，脚本通过 `localhost` 访问映射端口，CI 无需改地址。没有 Docker 的机器只能做静态检查，compose 实际跑通要看 compose-smoke CI。

## 升级

从只拒 https 带查询串、片段的旧版本升上来：旧版本会放过 `ssh://…?token=…`、`git@host:x.git?token=…`、`ssh://…#…` 这类地址（#155），已经存进 `repos.export_remote` 的不会自动清掉，`GET /repos` 照样回显。升级后查一遍，有就改掉（令牌已经外露的话顺手作废）：

```sql
SELECT repo_id, name, export_remote FROM repos WHERE export_remote ~ '[?#]';
-- 去掉 ? 或 # 及之后的部分；或者直接置空，之后重新登记
UPDATE repos SET export_remote = regexp_replace(export_remote, '[?#].*$', '')
WHERE export_remote ~ '[?#]';
```

## 备份

只要备份两个卷：`pgdata` 和 `s3data`。humd 本身不存东西，删了重建就行。

## 保留策略回收

v0.2 的回收作业会删掉保留规则之外的旧版本，默认关。打开前、以及规则配错后怎么恢复，见 [retention.md](./retention.md)：对象存储旧版本的生命周期规则、恢复区间行的 SQL、打开前的检查清单。
