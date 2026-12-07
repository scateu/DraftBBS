# Draft BBS：通过 IMAP 使用的公告板

使用 Go 编写的共享 BBS。把邮件保存到 **Drafts** 就是发帖，无需 SMTP
服务器，也没有用户密码数据库。帖子身份采用类似 4chan 的 tripcode 机制。

## 编译与启动

```sh
go mod download
go build -o draftbbs .
./draftbbs -host 127.0.0.1 -port 1143 -data-dir ./bbs_data
```

默认只监听本机。需要远程连接时可通过 SSH 隧道访问；`-host 0.0.0.0`
可监听所有 IPv4 网卡，但请先阅读本文的安全说明。

IMAP 登录名和密码任意，所有人访问同一组版面。登录凭据不代表帖子身份，
请勿填写真实邮箱密码。支持 SASL LOGIN、SASL PLAIN 和 IMAP LOGIN 命令。

## Alpine 配置

Alpine 可以显式选择 LOGIN：

```text
{localhost:1143/notls/auth=LOGIN/user=bbs}INBOX
```

将 `localhost` 替换为实际服务器地址，或者使用本地 SSH 隧道的地址。
草稿保存位置必须是同一服务器的 Drafts：

```text
{localhost:1143/notls/auth=LOGIN/user=bbs}Drafts
```

如果 Alpine 仍提示 `insecure server advertised AUTH=PLAIN`，可在隐藏设置
`disable-these-authenticators` 中加入 `PLAIN`。这个设置也会影响其他账号。
服务器保留 PLAIN 供其他客户端使用。LOGIN 只是 Base64 编码，不是加密。

### 为什么未知版面的帖子写入了 INBOX，却在 Alpine 中看不到？

`INBOX` 是 IMAP 标准的特殊收件箱名称，但仍是一个正常、可选择的邮箱。
标题 `[NewBoard] ...` 在 NewBoard 不存在时会转入 BBS 服务器的 `INBOX`，
对应磁盘文件 `bbs_data/INBOX`；不会自动创建 NewBoard。

Alpine 界面里的简写 `INBOX` 通常指向它配置的主收件箱，不一定是 BBS 的
INBOX。仅添加 BBS 文件夹集合，不一定会改变主收件箱的位置。
如果在磁盘中看到了帖子，请先用 Alpine 的 **G（Goto Folder）** 打开完整路径：

```text
{localhost:1143/notls/auth=LOGIN/user=bbs}INBOX
```

若 BBS 就是主账号，可以将 Alpine 的 `inbox-path` 设置为上述完整路径。
若还要保留原邮箱，可在 `incoming-folders` 中另加一个有明确名称的入口：

```text
incoming-folders=BBS-INBOX {localhost:1143/notls/auth=LOGIN/user=bbs}INBOX
```

按需启用 `enable-incoming-folders`，再从 incoming folders 中进入 BBS-INBOX。
不要把原邮箱的 INBOX 和 BBS 的 INBOX 混为一谈。如果完整路径仍看不到帖子，
请核对连接的主机、端口，以及该服务器进程实际使用的 `-data-dir`。

## 发帖与回复

默认版面为 `公告`、`水区`、`技术`、`随机`，另有兜底收件箱 `INBOX` 和
始终为空的发布入口 `Drafts`。公告版面首次启动时生成使用指南。

1. 新建邮件，将 From 设置为 `昵称#密码`。
2. 标题写为 `[技术] 我的帖子` 等，以已有版面名称开头。
3. 保存到服务器的 Drafts；服务器立即发布到目标版面。

以下 From 写法都支持，也支持 MIME 编码的中文显示名：

```text
nickname#secret
"nickname#secret"
"nickname#secret" <anything@example.com>
```

保存后的 From 类似 `"nickname!身份码" <bbs@draftbbs>`。原邮箱地址和 From
中的密码不保存。身份码由服务器私有密钥、昵称及密码计算得到。
昵称不能包含 `!`，以防无密码发帖者伪造受保护的身份。
不带密码也能发帖，但不能通过客户端删除这种帖子。

直接回复原帖，再保存到 Drafts 即可回帖。路由时忽略开头的 `Re:`、`回复:`、
`Aw:`、`Sv:` 等已知前缀，支持重复前缀。只识别去掉前缀后的开头版面标签：

```text
Re: [随机] 测试
Re: 回复: [技术] 测试
```

没有版面标签的回复，如果能通过线程引用找到父帖，则继承父帖所在版面。
其他没有标签或标签指向未知版面的帖子进入 INBOX，不自动创建版面。
支持 UTF-8、GB2312/GBK、Big5 等编码的标题，保存时统一为 UTF-8。

`In-Reply-To` 和 `References` 保留，供客户端组织回复树。客户端提供的
Message-ID 一律替换为服务器随机 ID，避免泄漏客户端主机信息。
仅保留 From、Subject、Date、Message-ID 和线程引用等必要头字段。

HTML 邮件转为纯文本；支持嵌套 MIME、Base64、quoted-printable 和常见字符集。
附件被丢弃，单封邮件上限为 1 MiB。HTML 转换是简易转换，不是完整浏览器解析器。

**保存就是公开发布，不是私人草稿。** 客户端自动保存可能发布未完成的内容，
或产生重复帖子。建议关闭自动保存。SMTP 发送邮件不是本程序的发帖方式。

## 删除帖子

回复目标帖子，使用原来的 `昵称#密码`，在正文第一条非空行单独写一个命令：

```text
/delete
/remove
/del
/删除
```

然后保存到 Drafts。服务器通过 `In-Reply-To` 定位目标，缺少时使用
References 中最后一个 ID。只有匹配原帖受保护身份的作者才能删除。
成功时删除原帖且不保存命令邮件；已有回复保留。

身份不匹配时，在目标版面公开保存一封以 `authenticate failed` 开头的通知，
包含原命令正文，但不保留 From 中提供的密码。缺少密码或找不到目标的命令被拒绝。
请勿在正文中另写秘密，因为正文可能被保留在失败通知中。

所有帖子始终已读。修改 Flag 和 EXPUNGE 作为兼容性空操作接受，不能通过
标准 IMAP 删除、星标或修改已读状态。禁止 COPY 和向 Drafts 以外的目录 APPEND。

## 客户端刷新

服务器向选中的版面发送新增帖子的 `EXISTS` 和删除帖子的 `EXPUNGE` 更新，
包括由其他连接发布的帖子，避免 Alpine 必须重启才看到回复。
NOOP 会检查磁盘上的外部修改。尚未实现 IDLE。

SEARCH 支持正文、头字段、Flag、日期、布尔条件及序号/UID；FETCH 支持
MIME 部分、头字段筛选及部分读取。

## 版面管理与存储

每个版面对应一个 mboxrd 文件。启动时扫描数据目录中名称有效、非隐藏的普通文件，
作为已有版面。管理员创建新版面的方式：

```sh
touch bbs_data/NewBoard
```

重启服务器后即可使用 `[NewBoard]` 发帖。客户端不能创建、重命名或删除版面。
新建版面不会把之前已经转入 INBOX 的帖子自动迁走。

写入使用排他 `.lock` dotlock 和 `flock`，再通过临时文件同步、原子重命名落盘。
外部编辑器应遵守相同的 dotlock 约定，尤其是在替换文件时。
直接用 vim 等不协调加锁的工具编辑前，请停止服务器，避免丢失并发帖子。
锁等待上限为五秒；崩溃后只有确认没有写入者运行，才能手动清理残留 `.lock`。

读取及修改前重新加载 mbox，因此管理员修改会在下次客户端刷新时生效。
隐藏文件 `.版面.uids.json` 维护跨删除、重启及外部修改的递增 UID。
被编辑的邮件获得新 UID；删除状态文件会重置该邮箱的 UIDVALIDITY。
备份时应包含这些状态文件。

服务器首次启动生成私有 HMAC-SHA256 密钥 `.tripcode-key`，文件权限为 0600。
**密钥必须保密并备份**：丢失或更换后，原作者无法继续认证删除原帖。
可通过 `BBS_SALT` 或 `-salt` 覆盖密钥。本版本身份算法与原型不同；旧帖如需
继续使用旧身份，须由管理员迁移，或直接手工管理删除。程序没有身份密码数据库。

## 安全边界

没有内置 TLS，默认监听本机。公开部署请使用 SSH 隧道或 TLS 代理。
LOGIN 与 PLAIN 都不能保护传输，From 中的发帖密码也会在明文连接上暴露。
使用专门的发帖密码，不要复用真实邮箱或其他账号密码。

任何用户都能阅读全部版面并发布内容。Tripcode 证明持有同一个秘密，并非注册账号。
程序尚未提供限流、配额、反垃圾及完善的审核机制；保护删帖权限不等于能抵御滥用。
数据目录应只允许可信管理员写入，不应放入其他任意文件。

`draftbbs.py` 为早期实验版本，不参与 Go 服务器运行。
