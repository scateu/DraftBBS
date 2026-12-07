# Draft BBS

A shared bulletin board over IMAP, written in Go. Save to **Drafts** to publish;
no SMTP server or user database is needed.

## Run

```sh
go mod download
go build -o draftbbs .
./draftbbs -host 127.0.0.1 -port 1143 -data-dir ./bbs_data
```

Configure an IMAP account at this address with any login name and password.
Login credentials do not establish post ownership. Set the client's drafts
mailbox to `Drafts`. Saving is publication, not private storage: autosaving
clients can publish unfinished messages or duplicate drafts. Disable autosave
where possible. SMTP sending is not supported.

Default folders: `INBOX`, `公告` (including a welcome message), `水区`, `技术`, `随机`.
Existing regular, non-hidden mbox files become boards at startup. Administrators
can create a board by creating an empty mbox file and restarting. Clients cannot
create, rename, or delete shared folders.

## Posting

Set From to `nickname#secret`, `"nickname#secret"`, or
`"nickname#secret" <anything@example.com>`. Encoded display names work too.
Stored From becomes `"nickname!tripcode" <bbs@draftbbs>`; the supplied address and
secret are discarded. Nicknames containing `!` are rejected to prevent spoofing
protected identities. Posts without a secret cannot be deleted through IMAP.

Use `[技术] Hello` as Subject. Leading reply prefixes (`Re:`, `回复:`, `Aw:`, `Sv:`,
and others, including repeated prefixes) are ignored for routing. Only a leading
board tag is recognized. Missing or unknown boards go to the real `INBOX`;
unknown tags never create boards. Only Drafts accepts appends and remains empty.

Reply in your mail client and save to Drafts. `In-Reply-To` and `References` are
preserved for conversation trees. Client Message-IDs are replaced with random
server IDs. Only From, Subject, Date, Message-ID, and thread reference headers
are retained. HTML is converted to plain text; nested MIME, base64,
quoted-printable, and common declared charsets are supported. Attachments are
discarded. Messages are limited to 1 MiB.

## Deletion

Reply with the same `nickname#secret`. Put `/delete`, `/remove`, `/del`, or `/删除`
alone on the first nonblank body line and save. The target is identified by
`In-Reply-To`, falling back to the last References ID. Only the matching protected
identity can delete it. Successful commands are not stored; existing replies
remain. Incorrect ownership attempts are published in the target board as
`authenticate failed` notices including the original body, without the From
password. Missing credentials or unknown targets are rejected.

All messages are permanently seen. Flag operations and EXPUNGE are no-ops for
client compatibility. COPY and appends outside Drafts are rejected. SEARCH
supports body, header, flag, date, boolean, and sequence/UID criteria; FETCH
supports MIME sections, header inclusion/exclusion, and partial reads.

## Administration

One mboxrd file per folder stores messages. Writes use exclusive `.lock`
dotlocks plus `flock`, synced temporary files, and atomic rename. Cooperating
editors must use the same dotlock convention, especially across replacement.
Stop the server before uncoordinated vim edits. Locks time out after five seconds;
remove stale locks after crashes only when no writer is running.

Contents reload on reads and before writes, so external edits appear on the next
client refresh. IDLE push is not implemented. Hidden `.BOARD.uids.json` files
preserve monotonically allocated UIDs across deletion, restart, and external
edits. Edited messages receive new UIDs. Removing state resets UIDVALIDITY.
Back up the state files along with the mboxes.

The server generates a private HMAC-SHA256 key in `.tripcode-key` (mode 0600).
Keep it secret and back it up: losing or changing it prevents existing authors
from authenticating deletion requests. `BBS_SALT` or `-salt` overrides the key.
This stronger scheme changes identities from the prototype; legacy posts need
administrator migration or manual deletion. No password database is maintained.

## Security limits

The default listener is loopback. There is no built-in TLS: use an SSH tunnel or
TLS-terminating proxy before exposing it because From secrets cross the wire.
Everyone can read all boards and publish. Tripcodes prove possession of a
secret, not registered accounts; use strong secrets. Rate limiting, quotas,
moderation, spam prevention, and a full HTML parser are outside this minimal
server. Deletion protection alone does not prevent public-service abuse.
The data directory must be trusted administrator-only storage.

`draftbbs.py` is the original experiment and is not used by the Go server.
