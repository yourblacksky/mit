# MIT

<p align="center">
  <strong>为大型二进制文件而生的增量版本管理工具</strong>
</p>

<p align="center">
  <img alt="Go 1.24+" src="https://img.shields.io/badge/Go-1.24%2B-00ADD8?logo=go&logoColor=white">
  <img alt="License Apache-2.0" src="https://img.shields.io/badge/License-Apache--2.0-blue">
</p>

MIT 保留 Git 熟悉的 `add / commit / branch / merge / push / pull / clone` 工作流，
并使用内容定义分块（CDC）、BLAKE3 全局去重和 Zstandard 压缩来存储文件。
当大文件只有局部变化时，通常只需保存和传输受影响的数据块。

适用于素材库、模型、音视频、工程资源等大文件场景。目前推荐用于本地管理、
实验环境和小团队协作；生产部署需自行补充 HTTPS、权限、备份和监控。

[快速开始](#快速开始) · [核心能力](#核心能力) · [远端协作](#远端协作) ·
[命令速查](#命令速查) · [设计与限制](#设计与限制)

## 核心能力

| 能力 | 说明 |
|---|---|
| 增量存储 | FastCDC 风格分块，局部修改只产生受影响的新块 |
| 内容寻址 | 新仓库使用 BLAKE3，跨文件、跨快照全局去重 |
| 按需压缩 | 使用 Zstandard；对 ZIP、GLB、WebP 等已压缩格式自动跳过 |
| 快速暂存 | index stat cache 跳过未变化文件，变化文件并行分块、哈希和压缩 |
| Merkle 快照 | commit 引用 tree/blob，只遍历发生变化的目录 |
| Git 风格历史 | 支持分支、轻量标签、detached HEAD、短 ID 和 first-parent log |
| 合并与整理 | 支持三方合并、文本 diff3、rebase、stash 和三种 reset 模式 |
| 远端同步 | 原生块协议只传缺失块，支持断点续传和 fast-forward 保护 |
| Git 兼容 | 标准 Git smart HTTP 和 Git LFS Batch API |
| 存储维护 | pack、repack、安全 GC、完整性校验和崩溃恢复 |

## 快速开始

### 安装

需要 Go 1.24 或更高版本：

```bash
git clone https://github.com/yourblacksky/mit.git
cd mit
go install ./cmd/mit
```

也可以直接构建：

```bash
go build -o mit ./cmd/mit
```

### 创建仓库

```bash
mkdir assets && cd assets
mit init

mit add .
mit commit -m "first version"

# 修改文件后再次提交
mit status
mit diff --stat
mit add .
mit commit -m "update model"
mit log
```

### 分支与合并

```bash
mit branch feature/assets
mit checkout feature/assets

# 修改素材并提交
mit add assets/model.glb
mit commit -m "update model"

mit checkout main
mit merge feature/assets
```

文本冲突会生成标准冲突标记，解决后执行 `mit add` 和 `mit commit`。
MIT 不会尝试拼接 PSD、GLB、PNG、MP4 等二进制文件；双方同时修改同一二进制文件时，
会安全拒绝合并。

## 远端协作

MIT 提供三种远端入口：

| 入口 | 客户端 | 服务端增量存储 | 网络增量 |
|---|---|---:|---:|
| MIT 原生协议 | `mit` | 是 | 是，只传缺失块 |
| Git smart HTTP | `git` | 是 | Git pack |
| Git LFS | `git-lfs` | 是 | 否，上传完整 LFS 文件 |

大二进制高频迭代优先使用 MIT 原生协议；需要接入现有 Git 工具链时，可使用
Git smart HTTP 或 Git LFS。

### MIT 原生协议

服务端在一个已初始化的 MIT 仓库中运行：

```bash
MIT_TOKEN=replace-with-a-secret \
  mit serve --listen 127.0.0.1:8080
```

客户端添加远端并同步：

```bash
mit remote add origin https://mit.example.com

MIT_TOKEN=replace-with-a-secret mit push origin main
MIT_TOKEN=replace-with-a-secret mit pull

mit clone https://mit.example.com project-assets
```

原生协议批量查询远端已有对象，只上传缺失的 CDC 块。下载中断后再次执行即可续传。
完整 wire format、CAS 更新规则和恢复流程见
[MIT HTTP Protocol v1](docs/protocol-v1.md)。

### 标准 Git

`mit serve` 同时实现 Git smart HTTP，标准 Git 客户端无需插件：

```bash
# 服务端
mit serve --listen 127.0.0.1:8080

# 客户端
git clone http://127.0.0.1:8080/repo
cd repo
git pull
git push origin main
```

Git 对象会映射为 MIT 快照、tree 和 blob，文件内容进入同一套 CDC 分块存储。
支持 clone、fetch、pull、push、分支和轻量标签；暂不支持 annotated tag、子模块、
符号链接、浅克隆和部分克隆。

### Git LFS

将普通 Git 仓库的 LFS 地址指向 MIT 服务：

```bash
git lfs install
git lfs track "*.glb" "*.psd" "*.flac"

git add .gitattributes model.glb
git commit -m "add model"
git push
```

LFS API 支持与 Git 仓库相同的路径前缀，例如从
`https://mit.example.com/repo` clone 时会自动使用
`https://mit.example.com/repo/info/lfs`；通常不需要另外设置 `lfs.url`。

LFS 文件上传后仍会在服务端进行分块、压缩和去重。受 Git LFS basic transfer
规范限制，网络传输单位仍是完整文件。

如果一个仓库先通过原生 `mit add/commit` 导入了已经展开的 LFS 实体，Git smart
HTTP 导出会读取版本内的 `.gitattributes`，把 `filter=lfs` 路径合成为标准 pointer，
并让 LFS download 直接复用实体已有的 CDC chunks，不复制大文件。Git push 回来的
pointer 也会映射回同一实体，因此原生 `mit checkout` 仍恢复完整文件。

## 命令速查

| 场景 | 命令 |
|---|---|
| 仓库 | `init`、`clone`、`status`、`log` |
| 暂存与提交 | `add`、`commit` |
| 历史与差异 | `diff`、`checkout`、`reset` |
| 分支与标签 | `branch`、`tag` |
| 整合修改 | `merge`、`rebase`、`stash` |
| 远端 | `remote`、`push`、`pull`、`serve` |
| 维护 | `count-objects`、`fsck`、`gc`、`repack` |

常用示例：

```bash
# add . 只处理当前目录；-A 处理整个仓库
mit add .
mit add -A

# reset
mit reset --soft HEAD~1
mit reset --mixed <commit>
mit reset --hard <commit>

# diff
mit diff --cached
mit diff --name-status main feature/assets
mit diff --stat

# stash 与远端整合策略
mit stash push -m "work in progress"
mit stash pop
mit pull --rebase
mit pull --ff-only

# 存储维护
mit count-objects -v
mit fsck
mit gc --dry-run
mit gc
mit repack
```

运行 `mit help` 查看完整参数。

## 工作原理

```text
commit
  └── root tree
       ├── child tree
       │    └── blob ──> CDC chunks
       └── blob ───────> CDC chunks
```

- 文件被切分为 64 KiB / 256 KiB / 1 MiB 的内容定义块。
- 数据块按内容哈希寻址，相同内容只保存一次。
- blob 记录文件元数据和块列表，tree 记录目录结构。
- 未变化的目录复用原 tree，diff、merge 和 status 只下钻变化的子树。
- `.mit/index.json` 另存 size、mtime、ctime、mode 和文件身份作为工作树缓存
  （Unix 使用 inode，Windows 使用 volume serial + File ID）；这些字段不进入
  blob/tree/commit，不会改变版本 ID。
- 一次 `mit add` 产生的新块会写入一个临时 pack，变化文件可并行处理；
  pack 完成后再统一同步并原子发布，避免每个块单独 `fsync`。
- 每个快照都是完整视图，恢复时直接拼装数据块，不依赖长 delta 链。

新仓库使用 BLAKE3；缺少哈希配置的旧仓库继续使用 SHA-256，无需迁移。
Git LFS 的 `oid` 按规范始终使用完整文件 SHA-256。

## 存储与可靠性

- 修改仓库的命令使用 `.mit/LOCK` 防止并发写入。
- checkout/reset 先生成目标树，再原子切换；中断后会自动恢复。
- `fsck` 校验对象哈希、长度、解压结果、路径和引用闭包。
- `gc` 只删除未被快照和暂存区引用的对象，建议先运行 `--dry-run`。
- `add` 将本次新增对象批量写入 pack；`repack` 可继续合并历史 pack 和 loose
  对象，减少 inode、pack 数量和文件打开开销。

## 测试结果

混合素材测试覆盖 TXT、Go、PNG 和 MP4，包括历史恢复、分支合并、冲突处理、
repack 和 pack 后恢复。

| 文件 | 局部修改 | 新增存储 | 原文件占比 |
|---|---|---:|---:|
| TXT（12.36 MB） | 中间修改一行 | 8.67 KiB | 0.0718% |
| Go（2.97 MB） | 中间修改一条记录 | 50.93 KiB | 1.7559% |
| PNG（215 KB） | 修改 64×64 区域 | 210.37 KiB | 约 100% |
| MP4（6.93 MB） | 修改 0.5 秒 | 900.40 KiB | 13.3081% |

十个快照共包含 214.33 MiB 逻辑历史，实际存储 8.94 MiB，约为 **23.98×**。
预压缩的小文件可能需要替换完整块，因此并非所有格式都能获得相同比例的收益。

## 鉴权与部署

设置 `MIT_TOKEN` 或使用 `mit serve --token` 后，服务接受 Bearer token 和 HTTP Basic：

```http
Authorization: Bearer <token>
```

生产环境请将服务放在 HTTPS 反向代理之后，并配置访问控制、请求大小限制、限速、
审计、监控与独立备份。当前一个 `mit serve` 进程只服务一个仓库。

## 设计与限制

MIT 目前专注普通文件和轻量标签，主要限制包括：

- 不保存空目录和符号链接。
- 二进制冲突按整个文件处理。
- rebase 冲突暂不提供续传状态。
- checkout 暂不支持历史树中同一路径在文件和目录之间转换。
- 尚未提供多仓库服务端和 S3 后端。

项目仍处于积极开发阶段，建议在重要数据上保留独立备份。

## License

[Apache License 2.0](LICENSE)
