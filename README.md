# mit

`mit` 是一个面向大二进制文件的增量版本管理工具。它保留 Git 熟悉的
`add/commit/branch/tag/diff/reset/merge/push/pull/clone` 工作流，但文件内容使用
内容定义分块（CDC）、BLAKE3 全局去重和 Zstd 压缩。修改大文件中间的一小部分时，
本地存储和 MIT 原生网络协议通常都只新增或传输受影响的块。

MIT 同时提供三种远端入口：

- MIT 原生 HTTP 协议：快照和二进制都由 MIT 管理，网络只传缺失块。
- Git smart HTTP 协议：标准 `git` 客户端直接 `clone/fetch/pull/push`，git 对象在
  服务端映射进 MIT 的 CDC 分块存储（见下文「Git smart HTTP 协议」）。
- Git LFS 兼容层：代码、文本和 LFS 指针继续走标准 Git；二进制完整文件通过标准
  LFS 上传，服务端再使用 MIT 分块、压缩和去重。

项目目前适合本地素材库、实验环境和小团队验证。生产部署仍建议配合 HTTPS 反向代理、
独立备份、权限控制和监控。

## 当前能力

- FastCDC 风格的 Gear Hash 内容定义分块（64 KiB / 256 KiB / 1 MiB）
- BLAKE3 内容寻址与跨文件、跨快照全局去重（旧仓库继续沿用 SHA-256，见下文「哈希算法」）
- Zstandard 块压缩
- 对 GLB、FLAC、KTX2、WebP、ZIP、ZST 等已压缩格式自动跳过二次压缩
- Merkle 树对象：commit 引用根 tree，tree 递归引用子 tree 和 blob，diff、merge
  和 status 的成本与变化的子树成正比而不是仓库规模
- 向后兼容读取 v1 扁平 JSON 快照清单（见下文「快照与树对象」）
- 父快照关系、短 ID 查找
- 仓库写锁，阻止并发的 `add`、`commit`、`checkout` 和 `gc`
- 可回滚 checkout：先完整生成目标树，再备份并切换；中断后自动恢复
- Git 风格 HEAD、分支、轻量 tag、detached HEAD 和 first-parent log
- `diff` 进行二进制树比较，`reset` 支持 soft、mixed 和 hard 模式
- 三方 merge、fast-forward、merge commit、文本逐行 diff3 合并（冲突标记 +
  MERGE_STATE 冲突生命周期）和二进制冲突安全拒绝
- `rebase` 按第一父链重放本地提交；`stash` 保存并恢复工作区状态
- `pull` 默认 merge 策略整合远端，可选 `--rebase` 或 `--ff-only`
- `.mitignore` 忽略规则，已跟踪文件不受忽略规则影响
- pack 文件与二进制扇出索引，显著减少大仓库的 inode 和文件打开开销
- 安全 GC，只删除未被任何快照和暂存区引用的对象，并重写紧凑 pack
- MIT HTTP 块协议：批量查询对象哈希，只传远端缺失的 CDC 块
- Git 风格 `remote/push/pull/clone`，支持断点续传和 fast-forward 保护
- Git smart HTTP 协议：标准 git 客户端直连 `mit serve` 做 clone/fetch/pull/push，
  git 对象（SHA-1）与 MIT 快照/树/blob 双向映射，推送内容进入 CDC 分块去重存储
- Git LFS Batch API 兼容层，LFS 文件在服务端继续使用 CDC + Zstd 存储
- 完整恢复、原子元数据写入、路径穿越防护
- 对所有被引用对象做解压、长度和哈希完整性校验

## 安装

需要 Go 1.24 或更新版本：

```bash
go install ./cmd/mit
```

也可以在项目目录直接构建：

```bash
go build -o mit ./cmd/mit
```

## 使用

命令行遵循 Git 的常用工作流，只把程序名从 `git` 换成 `mit`：

```bash
mkdir assets && cd assets
mit init

# 暂存并提交
mit add .
mit commit -m "first version"

# 修改文件后查看、暂存并再次提交
mit status
mit add .
mit commit -m "updated model"

mit log

# 分支、标签和二进制差异
mit branch feature/assets
mit checkout feature/assets
mit merge main
mit tag v1
mit diff --stat main feature/assets

# Git 相同的 reset 三种模式
mit reset --soft HEAD~1
mit reset --mixed <commit>
mit reset --hard <commit>

# 可使用完整 ID 或唯一短 ID
mit checkout a1b2c3d4

# 对应 Git 的底层检查命令
mit count-objects -v
mit fsck

# 先预览，再清理 add 过程中遗留且不再被引用的块
mit gc --dry-run
mit gc

# 只做 pack 合并，不改变快照
mit repack
```

远端协作：

```bash
# 服务端：在一个已初始化的 MIT 仓库中运行
MIT_TOKEN=replace-with-a-secret mit serve --listen 127.0.0.1:8080

# 客户端
mit remote add origin https://mit.example.com
MIT_TOKEN=replace-with-a-secret mit push origin main

mit clone https://mit.example.com project-assets
cd project-assets
MIT_TOKEN=replace-with-a-secret mit pull
```

当前支持的 Git 同名命令为：

```text
mit init [directory]
mit clone <url> [directory]
mit add [-A|--all] <pathspec>...
mit status
mit commit -m <message>
mit log [<revision>]
mit branch [<branch> [<start-point>]]
mit branch -d <branch>
mit tag [<tag> [<commit>]]
mit tag -d <tag>
mit diff [--cached|--stat|--name-status] [<commit> [<commit>]]
mit reset [--soft|--mixed|--hard] [<commit>]
mit merge [-m <message>] <commit>
mit rebase <onto>
mit stash [push|save [-m <message>]]
mit stash list
mit stash pop [<index>]
mit stash apply [<index>]
mit stash drop [<index>]
mit checkout [-f|--force] <commit>
mit remote [-v]
mit remote add <name> <url>
mit remote remove <name>
mit remote get-url <name>
mit push [--force] [<remote> [<branch>]]
mit pull [--rebase|--ff-only] [<remote> [<branch>]]
mit serve [--listen <address>] [--token <token>]
mit count-objects [-v]
mit fsck
mit gc [--dry-run]
mit repack
mit version
```

`mit add .` 只暂存当前目录及其子目录；`mit add -A` 和 Git 一样暂存整个仓库的
新增、修改和删除。`checkout` 会在存在未提交修改时拒绝覆盖，除非明确传入 `-f`。

## 分叉与三方合并

```bash
mit branch feature/assets
mit checkout feature/assets

# 修改并提交二进制素材
mit add assets/model.glb
mit commit -m "update model"

mit checkout main
mit merge feature/assets
```

合并规则：

- 当前提交是目标祖先：fast-forward。
- 目标已经是当前提交祖先：`Already up to date`。
- 两侧修改不同路径：以共同祖先执行三方树合并并生成 merge commit。
- 同一路径只在一侧变化：采用变化侧。
- 同一路径在两侧都修改，且三个版本都判定为文本（前 8000 字节无 NUL）：
  执行 diff3 风格的逐行三方合并。无冲突则直接提交合并结果；有冲突则把带
  标准冲突标记（`<<<<<<< HEAD` / `=======` / `>>>>>>> <branch>`）的文件写入
  工作区并记录 `.mit/MERGE_STATE.json`，HEAD 不移动。此时 `mit commit` 会拒绝
  未解决的冲突文件；编辑解决后 `mit add` 再 `mit commit` 即生成双亲 merge
  commit。
- 同一路径在两侧都修改且任一版本判定为二进制：报告二进制冲突，不移动
  HEAD、不修改 index 和工作区。

MIT 不会尝试把 PSD、GLB、PNG、MP4 等二进制内容拼在一起；二进制冲突始终
按整个文件处理。

## 哈希算法

`mit init` 创建的新仓库使用 BLAKE3 做全部内容寻址（CDC 块、tree、blob、快照 ID
以及文件完整性校验）。`.mit/config.json` 中 `"hash": "blake3"` 记录该选择；缺少
`hash` 字段的旧仓库继续完全使用 SHA-256，原有对象库、pack 和历史无需迁移即可
读写。不要手工切换已有仓库的 `hash` 字段——两种算法混用会导致校验失败。
`/mit/v1/info` 会公布服务端的 `hash`，push/pull 在算法不一致时拒绝传输；clone
会自动采用服务端的算法。

Git LFS 层的 `oid` 不受此影响：按 LFS 规范它始终是完整文件的 SHA-256，只有服务端
内部的 CDC 块寻址跟随仓库的哈希算法。

## 忽略文件

仓库根目录的 `.mitignore` 使用常见的 Git ignore 写法：

```gitignore
# 后缀
*.tmp
*.cache

# 整个目录
build/
renders/drafts/

# 重新包含
!important.tmp
```

支持 `*`、`?`、`**`、根目录 `/`、目录结尾 `/` 和否定规则 `!`。为了正确处理
否定规则，扫描时不会提前跳过被忽略目录。已经进入暂存区的文件仍会被 `mit add`
更新，新增的被忽略文件不会进入暂存区，也不会显示在 `mit status`。

## 并发与崩溃恢复

修改仓库的命令会创建 `.mit/LOCK`。另一个写命令会明确报出持锁进程，而不是并发
修改仓库。进程异常退出后锁文件会保留，以避免误判；确认原进程已经退出后可以手动
删除 `.mit/LOCK`。

checkout 事务保存在 `.mit/transactions/`。下一次写命令拿到锁后会自动恢复未完成
的事务；如果 HEAD、index 和工作区已经全部切换完成，则只清理事务目录。

`mit gc` 当前保留所有快照以及暂存区引用的对象，所以不会破坏历史或尚未提交的
内容。它只回收多次 `add`、失败操作等产生的无引用块。建议先运行 `mit gc --dry-run`。

## 分支、标签与 reset

`.mit/HEAD` 与 Git 一样，可以指向 `refs/heads/<branch>`，也可以直接保存 commit ID
形成 detached HEAD。新仓库默认使用 `main`：

```text
.mit/
├── HEAD
└── refs/
    ├── heads/
    │   ├── main
    │   └── feature/assets
    └── tags/
        └── v1
```

分支和 tag 都是轻量引用，不复制快照和对象。分支提交只推进当前分支，tag checkout
会进入 detached HEAD。

reset 的行为与 Git 一致：

| 模式 | 移动当前分支/HEAD | 重置 index | 重置工作区 |
|---|---:|---:|---:|
| `--soft` | 是 | 否 | 否 |
| `--mixed` | 是 | 是 | 否 |
| `--hard` | 是 | 是 | 是 |

因为 MIT 管理的是二进制内容，默认 diff 展示文件状态和前后大小，不尝试输出文本
行级 patch。`--name-only`、`--name-status`、`--stat` 和 `--cached` 可用于脚本和 CI。

merge commit 使用第一个父提交记录当前分支，并通过 `merge_parents` 保存其他父提交。
`HEAD~N` 沿第一父链查找，`HEAD^2` 可选择第二父提交。`fsck`、push 和 pull 都按提交
DAG 检查和传输 merge 历史。

## Pack 格式

新对象最初写入 `.mit/objects/`，便于快速增量提交。`mit repack` 将快照和暂存区
引用的所有对象合并为一个 pack：

```text
.mit/packs/
├── pack-<sha256>.pack
└── pack-<sha256>.idx
```

`.pack` 顺序保存对象的原始 MITO 记录，文件头为 `MITP` 和格式版本；`.idx` 使用
固定 48 字节二进制条目：

```text
32 bytes 对象哈希
 8 bytes pack offset
 8 bytes stored length
```

索引在打开仓库时一次加载，pack 文件保持打开并使用 `ReadAt` 读取，因此恢复大量
小块时不再为每个对象执行一次 open/close。提交新内容后只产生少量 loose 对象，
下次 `repack` 或 `gc` 再合并。pack 创建完成并同步到磁盘后才删除旧存储，中途失败
不会破坏已有 pack。

## MIT HTTP 块传输协议

`mit serve` 为当前仓库提供版本为 1 的 HTTP API。协议传输的是 MIT 原始对象记录，
对象本身已经经过内容定义分块、内容哈希寻址和按需 Zstd 压缩。

完整 wire format、CAS 规则和恢复流程见
[docs/protocol-v1.md](docs/protocol-v1.md)。

| 方法 | 路径 | 用途 |
|---|---|---|
| `GET` | `/mit/v1/info` | 协议版本、默认分支和 HEAD |
| `POST` | `/mit/v1/objects/batch` | 批量查询远端缺失对象 |
| `PUT/GET` | `/mit/v1/objects/{sha256}` | 上传或下载单个 CDC 块 |
| `PUT/GET` | `/mit/v1/snapshots/{id}` | 上传或下载快照清单 |
| `PUT/GET` | `/mit/v1/trees/{id}` | 上传或下载 tree 对象 |
| `PUT/GET` | `/mit/v1/blobs/{id}` | 上传或下载 blob 对象 |
| `PUT/GET` | `/mit/v1/refs/heads/{branch}` | CAS 更新或读取分支 |

push 流程：

1. 读取远端分支 ID，验证本地提交是 fast-forward。
2. 收集新提交引用的块 ID，并按每批 50,000 个查询远端。
3. 使用 4 个并发请求，只上传 `missing` 集合。
4. 上传快照清单。
5. 使用旧 ID + 新 ID 原子更新远端引用，避免并发覆盖。

pull/clone 反向执行同一流程。下载中断后，已落盘的对象和快照保持有效；再次执行会
重新扫描快照引用并只下载仍然缺失的块。`pull` 默认使用 merge 策略整合远端：可以
fast-forward 时直接推进；本地与远端分叉时自动创建 merge commit（文本冲突会带标记
并暂停）。`mit pull --rebase` 改为把本地提交按第一父链重放到远端 head 之上，
`mit pull --ff-only` 在非 fast-forward 时直接失败。两种整合方式都会拒绝覆盖
暂存、未暂存或冲突的未跟踪文件。

`mit rebase <onto>` 把当前分支相对共同祖先的第一父链提交逐个三方重放到 `<onto>`
之上；已经包含在上游的空变化会被丢弃。发生冲突时 rebase 不移动 HEAD 也不改动
工作区（暂不保留 rebase 续传状态）。

`mit stash` 把已跟踪工作区状态（暂存 + 未暂存，不含未跟踪文件）保存为一个以当前
HEAD 为父的普通 commit，并把工作区恢复到 HEAD。栈保存在 `.mit/stash.json`，栈顶
同时写入 `refs/stash`。`apply`/`pop` 通过三方合并把 stash 应用回工作区，变化以
未暂存形式出现；文本冲突同样产生标记并保留栈项。与 Git 的差异：stash 不区分保存
暂存区和工作区两个状态，`apply` 也要求工作区干净。

服务端在更新分支前会重新检查：

- 提交父链完整且无环；
- 清单中的路径安全；
- 所有块 ID、尺寸和文件总尺寸有效；
- 引用的每个对象已经存在；
- 非 `--force` 更新确实是 fast-forward。

### 鉴权与部署

设置 `MIT_TOKEN` 或传入 `mit serve --token` 后，三个协议都接受两种凭据形式：

```http
Authorization: Bearer <token>
```

或 HTTP Basic（用户名任意，密码为 token）。`mit` 客户端默认读取 `MIT_TOKEN` 并
发送 Bearer；git 客户端通常用 Basic：

```bash
git clone http://mit:$MIT_TOKEN@127.0.0.1:8080/repo
# 或者显式发送 Bearer：
git -c http.extraHeader="Authorization: Bearer $MIT_TOKEN" clone http://127.0.0.1:8080/repo
```

401 响应同时携带 Bearer 和 Basic 两种 challenge。生产环境应把服务放在 HTTPS 反向
代理后，并在代理层配置请求大小、限速、审计和更完整的用户权限；不要通过明文 HTTP
发送 token。

当前一个 `mit serve` 进程服务一个仓库。多仓库路由可以在反向代理或后续仓库服务层
实现。

## Git smart HTTP 协议

`mit serve` 同时实现 Git smart HTTP 协议 v0（pkt-line 帧、`info/refs` 广告、
`git-upload-pack`、`git-receive-pack`、side-band-64k 进度通道、packfile v2 的生成
与解析）。标准 git 客户端无需任何插件即可直连：

```bash
mit serve --listen 127.0.0.1:8080          # 在某个 mit 仓库中运行

git clone http://127.0.0.1:8080/repo       # 路径前缀任意，按后缀路由
cd repo
git pull
echo change > file && git add -A && git commit -m "change"
git push origin main                        # 推送进入 MIT 快照历史
```

### 三种 ID 的关系

git wire 层在映射层处理三套标识符，互不相混：

- **git 对象 ID**：`<type> <size>\0<content>` 的 SHA-1（40 位十六进制），只存在于
  git wire 层与 `.mit/git/` 映射目录；
- **MIT 块 ID**：仓库哈希（新仓库 BLAKE3，旧仓库 SHA-256）的原始块内容哈希，
  继续做跨文件、跨快照去重；推送进来的文件内容按同样的 CDC 参数分块，和本地
  `mit add` 产生的块完全一致地共享存储；
- **MIT 快照/tree/blob ID**：仓库哈希对规范化 JSON 的哈希；git 推送的 commit 在
  服务端落成普通 v2 快照（committer 时间作 `created_at`，commit message 作消息，
  多父映射到 `merge_parents`），随后可以被 `mit checkout/log/merge/fsck` 正常使用。

LFS 层的 `oid` 仍按 LFS 规范保持完整文件 SHA-256，不受 git wire 层影响。

### 双向映射

- **MIT → git（合成）**：快照确定性地合成为 git commit——tree 递归合成、author/
  committer 使用固定身份 `mit <mit@localhost>`、时间戳取快照 `created_at`（UTC）。
  同一快照永远合成同一个 git commit ID，因此 git 客户端反复克隆得到的 SHA-1 稳定。
  blob/tree 的 SHA-1 按需计算并缓存在 `.mit/git/`。注意合成身份属于编址方案的一
  部分：未来若修改它，所有已合成历史的 git 侧 ID 都会改变。
- **git → MIT（持久映射）**：推送的 commit/tree 保留原始字节（git 侧 ID 依赖
  author/committer 与 tree 条目字节序，无法从 MIT 数据重算），连同
  commit/tree/blob 的 ID 映射一起存于 `.mit/git/`。推送后再被克隆时按原始字节
  返回，`git pull` 不会看到伪造历史。

增量 fetch 使用 have/NAK 协商并排除客户端已有的 tree/blob；生成的 pack 不含
delta（自包含），解析侧完整支持 OFS_DELTA/REF_DELTA 并广告 `no-thin`（客户端总是
发送自包含 pack）。超过 8 MiB 的 pack 对象在接收时写入磁盘临时文件，不全量进内存。

### Git wire 层的边界

- 分支推送带 stale-info 校验；非 fast-forward 默认拒绝，`git push --force` 允许
  （与 git 服务端默认一致）；
- 支持轻量 tag 的推送与广告，支持分支创建与删除（当前签出分支除外）；
- 不支持 annotated tag（含 tag 对象的 push 整体拒绝）、符号链接、git 子模块
  （push 时明确报错）、浅克隆/部分克隆（`--depth`、`--filter`，客户端不会发起）；
- MIT 仓库中同一目录下同时存在文件 `d` 和目录 `d` 的快照无法表示为 git tree，
  该快照的克隆会报错（MIT 原生协议不受影响）；
- `.mit/git/` 中的映射与原始对象目前不参与 `gc` 的可达性统计（其引用的 CDC 块经
  由快照参与统计，不受影响）。

## Git LFS 兼容层

同一个 HTTP 服务实现 Git LFS basic transfer 的 Batch API：

```text
POST    /info/lfs/objects/batch
PUT/GET /info/lfs/objects/{oid}
POST    /info/lfs/objects/{oid}/verify
```

将普通 Git 仓库指向 MIT LFS 服务：

```bash
git lfs install
git lfs track "*.glb" "*.psd" "*.flac"
git config lfs.url https://mit.example.com/info/lfs

# 使用 Bearer token 时
git config http.https://mit.example.com/.extraheader \
  "Authorization: Bearer replace-with-a-secret"

git add .gitattributes model.glb
git commit -m "add model"
git push
```

LFS `oid` 是完整文件的 SHA-256。上传时服务端流式校验完整文件，然后进行 CDC
分块并复用现有块；下载时再按块拼装。LFS 记录也会进入 `fsck/repack/gc` 的可达性
计算，不会被误删。

需要明确区分两种增量：

| 入口 | 服务端存储增量 | 网络增量 |
|---|---:|---:|
| `mit push/pull/clone` | 是 | 是，只传缺失 CDC 块 |
| 标准 `git-lfs` | 是 | 否，LFS basic transfer 上传完整文件 |

因此，大二进制高频版本迭代优先使用 MIT 原生协议；Git LFS 层用于兼容现有
GitHub/GitLab/Gitee 工作流和 Git 工具链。

Git + MIT LFS 的数据流是：

```text
代码、文本、LFS 指针字符串 ──标准 Git──> GitHub / GitLab / Gitee

真实二进制 ──标准 Git LFS 完整文件上传──> MIT LFS 服务
                                          └─> CDC 分块
                                              SHA-256 去重
                                              按需 Zstd 压缩
```

标准 Git LFS basic transfer 的网络单位是完整文件；不能把服务端分块去重误解为
LFS 网络增量。需要网络块级增量时使用 `mit push/pull/clone`。

## 实际混合素材测试

公开测试仓库：[blasky/mit-tester](https://gitee.com/blasky/mit-tester)

测试覆盖 TXT、Go 源码、PNG 和 MP4，包括顺序版本、历史恢复、分支分叉、无冲突
三方合并、二进制冲突拒绝、repack 和 pack 后恢复。

| 类型 | 基线大小 | 局部修改 | 新增存储 | 文件占比 |
|---|---:|---|---:|---:|
| TXT | 12,360,000 B | 中间修改一行 | 8.67 KiB | 0.0718% |
| Go 源码 | 2,970,043 B | 中间修改一条记录 | 50.93 KiB | 1.7559% |
| PNG | 215,387 B | 修改 64×64 区域并重新编码 | 210.37 KiB | 约 100% |
| MP4 | 6,928,161 B | 修改 0.5 秒并重新编码 | 900.40 KiB | 13.3081% |

PNG 已压缩且整体落在一个 CDC 块中，因此这次修改替换了完整块。这说明小型预压缩
文件不一定能获得块级收益；TXT、源码和较大的 MP4 则复用了大部分旧块。

十个快照的测试结果：

- 214.33 MiB 逻辑历史
- 84 个唯一对象
- 8.94 MiB 实际存储
- 约 23.98x 逻辑历史/存储比
- repack 后 loose 对象为 0
- repack 前后 `fsck` 均通过
- 从 pack 恢复基线后，四类文件 SHA-256 全部一致

`.mit/` 是仓库存储目录：

```text
.mit/
├── HEAD              # 当前分支或 detached commit
├── config.json
├── index.json        # 暂存区
├── remotes.json      # 远端名称到 URL 的映射
├── MERGE_STATE.json  # 未完成的冲突合并（解决后删除）
├── stash.json        # stash 栈
├── LOCK              # 仓库写锁
├── objects/          # 内容哈希寻址的 loose 数据块
├── packs/            # pack 数据与二进制索引
├── snapshots/        # commit 清单（v2 只含元数据与根 tree 哈希）
├── trees/            # 目录 tree 对象（Merkle 树）
├── blobs/            # 文件 blob 对象（模式、大小、块列表）
├── refs/
│   ├── heads/        # 本地分支
│   ├── tags/         # 轻量 tag
│   ├── remotes/      # 远端跟踪分支
│   └── stash         # stash 栈顶引用
├── lfs/              # Git LFS 文件到 CDC 块的映射
├── git/              # git wire 层的 ID 映射、推送的原始 git 对象与临时文件
└── transactions/     # checkout/reset 崩溃恢复事务
```

## 快照与树对象

v2 快照不再内联完整文件清单，而是引用一个根 tree 对象：

```text
commit ──> 根 tree ──┬──> 子 tree ──> blob（文件元数据 + CDC 块列表）
                     └──> blob
```

tree 和 blob 都由规范化 JSON 的内容哈希寻址，未变化的目录在新提交中
直接复用旧的子树哈希。因此：

- `diff <a> <b>` 只下钻哈希不同的子树，成本与变化的目录成正比；
- `merge` 对每个子树先做三方哈希比较，只有三方都不同的子树才递归；
- `status` 先比较 index 与 HEAD 的根树哈希，相同则跳过逐文件比较；
- `fsck` 会校验每个 tree/blob 的校验和、块尺寸和路径安全；
- `gc`/`repack` 通过遍历 tree 计算数据块可达性；tree、blob 和快照属于
  元数据，和数据块分开存放，不会被 gc 回收。

旧仓库中的 v1 扁平清单仍然可以读取、恢复、作为父提交继续提交，也可以和
v2 快照互相 diff/merge（合并时会现场把扁平清单转成树对象）。新提交一律写
v2，无需显式迁移。push/pull 时 tree 和 blob 通过
`/mit/v1/trees/{id}`、`/mit/v1/blobs/{id}` 端点随快照一起传输。

每个快照都是完整视图，但物理存储只新增之前不存在的数据块。恢复时按清单读取并拼接
块，不依赖逐版本应用补丁，因此不会出现很长的 delta 链。

## 设计取舍

目前只处理普通文件，tag 也是轻量 tag。三方 merge 支持无冲突文件合并、文本逐行
diff3 合并（含冲突标记和 MERGE_STATE 生命周期）以及二进制冲突拒绝。rebase 按
第一父链重放且冲突时不保留续传状态。符号链接、空目录、多仓库服务端、S3 后端
会在后续版本补齐。checkout 暂不支持历史树中“同一路径从普通文件变成目录”这类
结构转换。
