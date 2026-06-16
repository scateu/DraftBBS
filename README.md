# Draft BBS

tripcode style BBS, served with IMAP

```
又名 IMAP BBS, 又名4chan over IMAP的用户鉴权了

1. 用户设置自己的FROM为:  scateu#passw0rd

2. 发帖: 用户建一个Draft，直接点保存； 
   2a. 服务器自动把这个帖子按Subject里的: [信区] 移动到对应目录
   2b. 服务器把#后面的密码替换为salted hash，甚至应该是hash(salt||username||password)，设置为新From: 如 From: scateu!C200SB   不落库，并作为用户身份proof，这一段也就作为显示名。此设计完全照搬4chan的设计
   2c. 或者以最后一行的签名为准? 算了 还是用户名From字段比较好

3. 删除: 用户以原From: scateu#passw0rd 在帖子后面回复空信 内容为delete。IMAP服务器收到之后检查一下身份合法性，按照message-id删;  注意把delete这条指令信息也一并删了，不进draft

4. IMAP Server关掉标准Delete功能; 允许所有人访问，不设密码; 或者允许设置一个通用的密码; 或所有密码都被接受; 或，用户名为username，密码为passw0rd，服务器直接记住并rewrite它的所有帖子?  不太好...


5. 公告信区:  提供新手指引;



好处: 
a. 这样随时可以备份走所有内容，提供镜像站
b. 标准IMAP
c. 也不用担心有人过来搞破坏
请你看一看如以最小风格来实现？ 我想大量基于dovecot，或者加一个imap proxy

----


请重构。保留原有的以"From"字段来验证用户对帖子所有权的设计。
1. 使用mbox文件作为backend，本程序`draftbbs`将会在当前目录或指定位置存取mbox文件。一个mbox文件代表一个IMAP的folder。
2. 用户发贴: 往Drafts目录里IMAP Store(保存)一封邮件，即为发贴。在subject里开头出现的"[版面]我来发个贴子" 将会自动移动到"版面"这个IMAP Folder，并写入“版面”这个mbox文件。生成或覆盖唯一的message-id，将其统一化。因为有一些email client会生成自己的message-id，从而泄漏隐私。有的client不生成message-id  
3. 回帖: 用户在email client直接点reply，然后点保存到Drafts里。由于subject里会变为 Re: 或 回复 或其它，这些Reply标记词可能不一样，需要处理。只要识别到有 [版面]，就自动移到对应的mbox/IMAP Folder里面。
4. 删除: 用户reply这封帖子，正文第一行(删除空白行后)只要有/delete /remove 或 /删除 或 /del ，本程序将根据From: 中的username#passw0rd计算出hash后的username!hashhash是否一致来决定是否允许删除。如不匹配，则将此信首加一行: authenticate failed，后面原文引用，store到对应的目录中。这样可以防止有人暴力试密码而不被发现。
5. 万一需要管理员删贴，则管理员只需要登到ssh服务器上，用alpine或vim直接编辑此mbox文件即可。draftbbs会自动reload mbox文件们。 
6. 需要考虑mbox的同时写操作的lock，以标准形式写到文件系统即可    
7. 所有IMAP用户不可改IMAP Flag 如star或已读。所有帖子都是已读状态。 

-----

另外，FROM 字段里 username#blahblahbah 和 “username#blahblah” 和 “username#blahblah” <something@example.com> 都是可以的; 所有的HTML标签在写入前都应该被转写成纯文本，不允许HTML邮件
```
