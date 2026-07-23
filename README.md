# mit

`mit` 是一个面向大二进制文件的本地增量快照工具。它采用类似 Git 的不可变快照，
但文件内容使用内容定义分块（CDC）和全局块去重；修改文件中间的一小段内容时，
通常只会产生少量新块。

这是第一阶段实现，目标是先打通可靠的本地存储内核。Git LFS 协议网关、远端同步、
垃圾回收和加密尚未实现。

## 当前能力

- FastCDC 风格的 Gear Hash 内容定义分块（64 KiB / 256 KiB / 1 MiB）
- SHA-256 内容寻址与跨文件、跨快照全局去重
- Zstandard 块压缩
- 对 GLB、FLAC、KTX2、WebP、ZIP、ZST 等已压缩格式自动跳过二次压缩
- JSON 快照清单、父快照关系、短 ID 查找
- 仓库写锁，阻止并发的 `add`、`commit`、`checkout` 和 `gc`
- 可回滚 checkout：先完整生成目标树，再备份并切换；中断后自动恢复
- Git 风格 HEAD、分支、轻量 tag、detached HEAD 和 first-parent log
- `diff` 进行二进制树比较，`reset` 支持 soft、mixed 和 hard 模式
- `.mitignore` 忽略规则，已跟踪文件不受忽略规则影响
- pack 文件与二进制扇出索引，显著减少大仓库的 inode 和文件打开开销
- 安全 GC，只删除未被任何快照和暂存区引用的对象，并重写紧凑 pack
- 完整恢复、原子元数据写入、路径穿越防护
- 对所有被引用对象做解压、长度和 SHA-256 完整性校验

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

当前支持的 Git 同名命令为：

```text
mit init [directory]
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
mit checkout [-f|--force] <commit>
mit count-objects [-v]
mit fsck
mit gc [--dry-run]
mit repack
mit version
```

`mit add .` 只暂存当前目录及其子目录；`mit add -A` 和 Git 一样暂存整个仓库的
新增、修改和删除。`checkout` 会在存在未提交修改时拒绝覆盖，除非明确传入 `-f`。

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
32 bytes object SHA-256
 8 bytes pack offset
 8 bytes stored length
```

索引在打开仓库时一次加载，pack 文件保持打开并使用 `ReadAt` 读取，因此恢复大量
小块时不再为每个对象执行一次 open/close。提交新内容后只产生少量 loose 对象，
下次 `repack` 或 `gc` 再合并。pack 创建完成并同步到磁盘后才删除旧存储，中途失败
不会破坏已有 pack。

`.mit/` 是仓库存储目录：

```text
.mit/
├── config.json
├── objects/       # SHA-256 寻址的不可变数据块
├── snapshots/     # 完整文件树清单
└── refs/latest    # 最新快照
```

每个快照都是完整视图，但物理存储只新增之前不存在的数据块。恢复时按清单读取并拼接
块，不依赖逐版本应用补丁，因此不会出现很长的 delta 链。

## 设计取舍

目前只处理普通文件，tag 也是轻量 tag。符号链接、空目录、merge/rebase、远端对象
存储会在后续版本补齐。checkout 暂不支持历史树中“同一路径从普通文件变成目录”
这类结构转换。

后续对接 GitHub、GitLab 或 Gitee 时，推荐在这个存储内核之上实现 Git LFS Batch
API。Git 仓库存文本指针，`mit` 存真实内容和 CDC 块；无需伪造 Git wire protocol。
