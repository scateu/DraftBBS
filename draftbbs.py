#!/usr/bin/env python3
"""
Draft BBS - 4chan over IMAP
A single-file IMAP server backed by mbox files.
Save a draft to post. Reply to reply. /delete to delete.
"""

import asyncio
import argparse
import email
import email.utils
import email.policy
import hashlib
import base64
import fcntl
import logging
import mailbox
import os
import re
import signal
import sys
import time
import uuid
from datetime import datetime, timezone
from pathlib import Path
from typing import Optional

log = logging.getLogger('draftbbs')

# ─── Configuration ───────────────────────────────────────────────────────────

DEFAULT_PORT = 1143
SALT = os.environ.get('BBS_SALT', 'draftbbs2025')
DEFAULT_BOARDS = ['公告', '水区', '技术', '随机']
DRAFTS_FOLDER = 'Drafts'

# Reply prefix patterns to strip when detecting board tags
REPLY_PREFIXES = re.compile(
    r'^(Re|Re:|RE:|回复|回复:|Fwd|Fwd:|FW:|转发|转发:|Aw:|Sv:|Vs:)\s*',
    re.IGNORECASE
)

# Delete command pattern: first non-blank line
DELETE_PATTERN = re.compile(
    r'^\s*/(delete|remove|del|删除)\s*$',
    re.IGNORECASE | re.MULTILINE
)

# Board tag in subject: [版面]
BOARD_TAG_RE = re.compile(r'\[([^\]]+)\]')


# ─── Tripcode / Identity ────────────────────────────────────────────────────

def parse_from_identity(from_str: str) -> tuple[str, Optional[str]]:
    """Parse 'username#password' from the From header's display name or addr.
    Returns (username, password) or (raw_name, None)."""
    name, addr = email.utils.parseaddr(from_str)
    raw = name.strip() if name.strip() else addr.split('@')[0] if addr else from_str
    raw = raw.strip()
    if '#' in raw:
        username, password = raw.split('#', 1)
        return username.strip(), password.strip()
    return raw, None


def make_tripcode(username: str, password: str) -> str:
    """Generate tripcode hash: base64(sha256(salt||username||password))[:8]"""
    raw = f"{SALT}||{username}||{password}".encode('utf-8')
    h = hashlib.sha256(raw).digest()
    return base64.b64encode(h).decode('ascii')[:8]


def make_display_from(username: str, password: Optional[str]) -> str:
    """username#pass -> username!ABCD1234 ; no password -> username!anonymous"""
    if password:
        tc = make_tripcode(username, password)
        return f"{username}!{tc}"
    return f"{username}!anonymous"


def extract_display_identity(from_str: str) -> Optional[str]:
    """Extract 'username!HASH' from a processed From header."""
    name, addr = email.utils.parseaddr(from_str)
    raw = name.strip() if name.strip() else addr.split('@')[0] if addr else from_str
    raw = raw.strip()
    if '!' in raw:
        return raw
    return None


# ─── Message Processing ─────────────────────────────────────────────────────

def generate_message_id() -> str:
    short = uuid.uuid4().hex[:12]
    ts = int(time.time())
    return f"<{ts}.{short}@draftbbs>"


def strip_reply_prefixes(subject: str) -> str:
    """Repeatedly strip Re:/回复/etc prefixes."""
    prev = None
    s = subject.strip()
    while s != prev:
        prev = s
        s = REPLY_PREFIXES.sub('', s).strip()
    return s


def detect_board(subject: str) -> Optional[str]:
    """Extract board name from [板块] in subject."""
    clean = strip_reply_prefixes(subject)
    m = BOARD_TAG_RE.search(clean)
    if m:
        return m.group(1).strip()
    return None


def get_text_body(msg: email.message.Message) -> str:
    """Extract first text/plain part."""
    if msg.is_multipart():
        for part in msg.walk():
            ct = part.get_content_type()
            if ct == 'text/plain':
                payload = part.get_payload(decode=True)
                if payload:
                    charset = part.get_content_charset() or 'utf-8'
                    return payload.decode(charset, errors='replace')
    else:
        payload = msg.get_payload(decode=True)
        if payload:
            charset = msg.get_content_charset() or 'utf-8'
            return payload.decode(charset, errors='replace')
    return ''


def is_delete_command(body: str) -> bool:
    """Check if first non-blank line is a delete command."""
    for line in body.splitlines():
        stripped = line.strip()
        if not stripped:
            continue
        return bool(re.match(
            r'^\s*/(delete|remove|del|删除)\s*$',
            stripped, re.IGNORECASE
        ))
    return False


def first_nonblank_line(text: str) -> str:
    for line in text.splitlines():
        if line.strip():
            return line.strip()
    return ''


# ─── mbox Manager ───────────────────────────────────────────────────────────

class MboxStore:
    """Thread-safe mbox store. One mbox file per board/folder."""

    def __init__(self, data_dir: str, boards: list[str]):
        self.data_dir = Path(data_dir)
        self.data_dir.mkdir(parents=True, exist_ok=True)
        self.boards = list(boards)
        self._mtimes: dict[str, float] = {}
        self._caches: dict[str, list[email.message.Message]] = {}
        self._locks: dict[str, asyncio.Lock] = {}

        # Ensure all board mbox files exist
        for board in self.boards:
            p = self._mbox_path(board)
            if not p.exists():
                p.touch()
            self._locks[board] = asyncio.Lock()

        # Also Drafts
        drafts_path = self._mbox_path(DRAFTS_FOLDER)
        if not drafts_path.exists():
            drafts_path.touch()
        self._locks[DRAFTS_FOLDER] = asyncio.Lock()

    def ensure_board(self, board: str):
        if board not in self.boards:
            self.boards.append(board)
            p = self._mbox_path(board)
            if not p.exists():
                p.touch()
            self._locks[board] = asyncio.Lock()

    def _mbox_path(self, folder: str) -> Path:
        # Sanitize
        safe = re.sub(r'[^\w\u4e00-\u9fff\-]', '_', folder)
        return self.data_dir / f"{safe}.mbox"

    def _lock_path(self, folder: str) -> Path:
        safe = re.sub(r'[^\w\u4e00-\u9fff\-]', '_', folder)
        return self.data_dir / f".{safe}.lock"

    def _file_lock(self, folder: str):
        """Return a context manager for filesystem-level flock."""
        return _FileLock(self._lock_path(folder))

    def list_folders(self) -> list[str]:
        """List all available folders (boards + Drafts)."""
        folders = [DRAFTS_FOLDER] + sorted(self.boards)
        return folders

    def read_messages(self, folder: str) -> list[dict]:
        """Read all messages from a folder's mbox.
        Returns list of dicts with 'uid', 'msg', 'raw_bytes', 'size'."""
        path = self._mbox_path(folder)
        if not path.exists():
            return []

        results = []
        with _FileLock(self._lock_path(folder)):
            mbox = mailbox.mbox(str(path))
            try:
                for i, (key, msg) in enumerate(mbox.items()):
                    raw = msg.as_bytes()
                    results.append({
                        'uid': i + 1,
                        'seq': i + 1,
                        'key': key,
                        'msg': msg,
                        'raw': raw,
                        'size': len(raw),
                    })
            finally:
                mbox.close()
        return results

    def append_message(self, folder: str, msg: email.message.Message):
        """Append a message to the folder's mbox file."""
        path = self._mbox_path(folder)
        with _FileLock(self._lock_path(folder)):
            mbox = mailbox.mbox(str(path))
            try:
                mbox.lock()
                mbox.add(msg)
                mbox.flush()
                mbox.unlock()
            finally:
                mbox.close()

    def delete_by_message_id(self, folder: str, message_id: str) -> bool:
        """Delete a message by Message-ID. Returns True if found and deleted."""
        path = self._mbox_path(folder)
        if not path.exists():
            return False

        with _FileLock(self._lock_path(folder)):
            mbox = mailbox.mbox(str(path))
            found = False
            try:
                mbox.lock()
                keys_to_remove = []
                for key, msg in mbox.items():
                    if msg.get('Message-ID', '').strip() == message_id.strip():
                        keys_to_remove.append(key)
                        found = True
                for key in keys_to_remove:
                    mbox.remove(key)
                if found:
                    mbox.flush()
                mbox.unlock()
            finally:
                mbox.close()
        return found

    def find_message_by_id(self, message_id: str) -> Optional[tuple[str, email.message.Message]]:
        """Search all folders for a message by Message-ID.
        Returns (folder, msg) or None."""
        for board in self.boards:
            path = self._mbox_path(board)
            if not path.exists():
                continue
            with _FileLock(self._lock_path(board)):
                mbox = mailbox.mbox(str(path))
                try:
                    for key, msg in mbox.items():
                        if msg.get('Message-ID', '').strip() == message_id.strip():
                            return (board, msg)
                finally:
                    mbox.close()
        return None


class _FileLock:
    """Simple flock-based file lock context manager."""

    def __init__(self, path: Path):
        self.path = path

    def __enter__(self):
        self.fd = open(self.path, 'w')
        fcntl.flock(self.fd, fcntl.LOCK_EX)
        return self

    def __exit__(self, *args):
        fcntl.flock(self.fd, fcntl.LOCK_UN)
        self.fd.close()


# ─── IMAP Protocol Handler ──────────────────────────────────────────────────

class IMAPSession:
    """Handles one IMAP client connection."""

    def __init__(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter,
                 store: MboxStore):
        self.reader = reader
        self.writer = writer
        self.store = store
        self.state = 'NOT_AUTHENTICATED'  # -> AUTHENTICATED -> SELECTED
        self.selected_folder: Optional[str] = None
        self._selected_messages: list[dict] = []
        self.peer = writer.get_extra_info('peername')

    async def run(self):
        log.info(f"Connection from {self.peer}")
        await self.send_untagged('OK', 'Draft BBS ready - save a draft to post!')
        try:
            while True:
                line = await self.reader.readline()
                if not line:
                    break
                line_str = line.decode('utf-8', errors='replace').rstrip('\r\n')
                if not line_str.strip():
                    continue
                log.debug(f"C: {line_str}")
                await self.handle_line(line_str)
        except (asyncio.IncompleteReadError, ConnectionResetError, BrokenPipeError):
            pass
        finally:
            log.info(f"Disconnected {self.peer}")
            self.writer.close()

    async def send(self, data: str):
        log.debug(f"S: {data}")
        self.writer.write((data + '\r\n').encode('utf-8'))
        await self.writer.drain()

    async def send_bytes(self, data: bytes):
        self.writer.write(data)
        await self.writer.drain()

    async def send_untagged(self, resp: str, text: str):
        await self.send(f'* {resp} {text}')

    async def send_tagged(self, tag: str, resp: str, text: str):
        await self.send(f'{tag} {resp} {text}')

    async def handle_line(self, line: str):
        # Parse: TAG COMMAND [args...]
        # Handle literal continuation for APPEND
        parts = line.split(None, 2)
        if len(parts) < 2:
            if parts:
                await self.send_tagged(parts[0], 'BAD', 'Invalid command')
            return

        tag = parts[0]
        cmd = parts[1].upper()
        args = parts[2] if len(parts) > 2 else ''

        handler = getattr(self, f'cmd_{cmd}', None)
        if handler:
            try:
                await handler(tag, args, line)
            except Exception as e:
                log.exception(f"Error handling {cmd}")
                await self.send_tagged(tag, 'BAD', f'Internal error: {e}')
        else:
            await self.send_tagged(tag, 'BAD', f'Unknown command {cmd}')

    # ─── IMAP Commands ───────────────────────────────────────────────────

    async def cmd_CAPABILITY(self, tag, args, line):
        await self.send_untagged('CAPABILITY',
                                 'IMAP4rev1 LITERAL+ IDLE NAMESPACE')
        await self.send_tagged(tag, 'OK', 'CAPABILITY completed')

    async def cmd_NOOP(self, tag, args, line):
        await self.send_tagged(tag, 'OK', 'NOOP completed')

    async def cmd_LOGOUT(self, tag, args, line):
        await self.send_untagged('BYE', 'Draft BBS logging out')
        await self.send_tagged(tag, 'OK', 'LOGOUT completed')
        self.writer.close()

    async def cmd_LOGIN(self, tag, args, line):
        # Accept any credentials
        self.state = 'AUTHENTICATED'
        await self.send_tagged(tag, 'OK', 'LOGIN completed. Welcome to Draft BBS!')

    async def cmd_AUTHENTICATE(self, tag, args, line):
        # Reject AUTHENTICATE, force LOGIN (simpler)
        await self.send_tagged(tag, 'NO', 'Use LOGIN instead')

    async def cmd_NAMESPACE(self, tag, args, line):
        await self.send('* NAMESPACE (("" "/")) NIL NIL')
        await self.send_tagged(tag, 'OK', 'NAMESPACE completed')

    async def cmd_LIST(self, tag, args, line):
        # Parse LIST reference mailbox
        # Typical: LIST "" "*" or LIST "" "%"
        if self.state == 'NOT_AUTHENTICATED':
            await self.send_tagged(tag, 'NO', 'Not authenticated')
            return

        # Always return all folders
        folders = self.store.list_folders()
        for f in folders:
            if f == DRAFTS_FOLDER:
                await self.send(f'* LIST (\\Drafts \\NoInferiors) "/" "{f}"')
            elif f == '公告':
                await self.send(f'* LIST (\\NoInferiors) "/" "{f}"')
            else:
                await self.send(f'* LIST (\\NoInferiors) "/" "{f}"')

        # Also advertise INBOX as alias for 公告
        await self.send(f'* LIST (\\NoInferiors) "/" "INBOX"')
        await self.send_tagged(tag, 'OK', 'LIST completed')

    async def cmd_LSUB(self, tag, args, line):
        # Same as LIST for subscribed
        if self.state == 'NOT_AUTHENTICATED':
            await self.send_tagged(tag, 'NO', 'Not authenticated')
            return
        folders = self.store.list_folders()
        for f in folders:
            await self.send(f'* LSUB () "/" "{f}"')
        await self.send(f'* LSUB () "/" "INBOX"')
        await self.send_tagged(tag, 'OK', 'LSUB completed')

    async def cmd_SUBSCRIBE(self, tag, args, line):
        await self.send_tagged(tag, 'OK', 'SUBSCRIBE completed')

    async def cmd_UNSUBSCRIBE(self, tag, args, line):
        await self.send_tagged(tag, 'OK', 'UNSUBSCRIBE completed')

    async def cmd_STATUS(self, tag, args, line):
        if self.state == 'NOT_AUTHENTICATED':
            await self.send_tagged(tag, 'NO', 'Not authenticated')
            return

        # Parse: "foldername" (MESSAGES RECENT UNSEEN UIDNEXT UIDVALIDITY)
        m = re.match(r'"?([^"]*)"?\s*\(([^)]+)\)', args)
        if not m:
            await self.send_tagged(tag, 'BAD', 'Invalid STATUS arguments')
            return

        folder_name = m.group(1)
        items_str = m.group(2).upper()

        folder = self._resolve_folder(folder_name)
        messages = self.store.read_messages(folder)
        count = len(messages)

        parts = []
        if 'MESSAGES' in items_str:
            parts.append(f'MESSAGES {count}')
        if 'RECENT' in items_str:
            parts.append('RECENT 0')
        if 'UNSEEN' in items_str:
            parts.append('UNSEEN 0')
        if 'UIDNEXT' in items_str:
            parts.append(f'UIDNEXT {count + 1}')
        if 'UIDVALIDITY' in items_str:
            mbox_path = self.store._mbox_path(folder)
            uidval = int(mbox_path.stat().st_mtime) if mbox_path.exists() else 1
            parts.append(f'UIDVALIDITY {uidval}')

        await self.send(f'* STATUS "{folder_name}" ({" ".join(parts)})')
        await self.send_tagged(tag, 'OK', 'STATUS completed')

    def _resolve_folder(self, name: str) -> str:
        if name.upper() == 'INBOX':
            return '公告'
        # Try direct match
        for f in self.store.list_folders():
            if f == name:
                return f
        # Try case insensitive
        for f in self.store.list_folders():
            if f.lower() == name.lower():
                return f
        return name

    async def cmd_SELECT(self, tag, args, line):
        await self._select_folder(tag, args, readonly=False)

    async def cmd_EXAMINE(self, tag, args, line):
        await self._select_folder(tag, args, readonly=True)

    async def _select_folder(self, tag, args, readonly=False):
        if self.state == 'NOT_AUTHENTICATED':
            await self.send_tagged(tag, 'NO', 'Not authenticated')
            return

        folder_name = args.strip().strip('"')
        folder = self._resolve_folder(folder_name)

        if folder != DRAFTS_FOLDER and folder not in self.store.boards:
            # Auto-create board if someone selects it
            self.store.ensure_board(folder)

        self._selected_messages = self.store.read_messages(folder)
        self.selected_folder = folder
        self.state = 'SELECTED'

        count = len(self._selected_messages)
        mbox_path = self.store._mbox_path(folder)
        uidval = int(mbox_path.stat().st_mtime) if mbox_path.exists() else 1

        await self.send(f'* {count} EXISTS')
        await self.send('* 0 RECENT')
        await self.send(f'* OK [UIDVALIDITY {uidval}]')
        await self.send(f'* OK [UIDNEXT {count + 1}]')
        await self.send('* FLAGS (\\Seen)')
        await self.send('* OK [PERMANENTFLAGS ()]')  # No writable flags

        mode = 'READ-ONLY' if readonly else 'READ-WRITE'
        await self.send_tagged(tag, 'OK', f'[{mode}] SELECT completed')

    async def cmd_CLOSE(self, tag, args, line):
        self.selected_folder = None
        self._selected_messages = []
        self.state = 'AUTHENTICATED'
        await self.send_tagged(tag, 'OK', 'CLOSE completed')

    async def cmd_CHECK(self, tag, args, line):
        await self.send_tagged(tag, 'OK', 'CHECK completed')

    async def cmd_FETCH(self, tag, args, line):
        if self.state != 'SELECTED':
            await self.send_tagged(tag, 'NO', 'No mailbox selected')
            return

        # Refresh messages
        self._selected_messages = self.store.read_messages(self.selected_folder)

        # Parse sequence set and data items
        m = re.match(r'(\S+)\s+\(?(.*?)\)?\s*$', args)
        if not m:
            await self.send_tagged(tag, 'BAD', 'Invalid FETCH arguments')
            return

        seq_str = m.group(1)
        items_str = m.group(2)

        indices = self._parse_sequence_set(seq_str, is_uid=False)
        await self._do_fetch(tag, indices, items_str, is_uid=False)

    async def cmd_UID(self, tag, args, line):
        """Handle UID prefixed commands."""
        if self.state != 'SELECTED':
            await self.send_tagged(tag, 'NO', 'No mailbox selected')
            return

        parts = args.split(None, 1)
        if not parts:
            await self.send_tagged(tag, 'BAD', 'Invalid UID command')
            return

        subcmd = parts[0].upper()
        subargs = parts[1] if len(parts) > 1 else ''

        if subcmd == 'FETCH':
            self._selected_messages = self.store.read_messages(self.selected_folder)
            m = re.match(r'(\S+)\s+\(?(.*?)\)?\s*$', subargs)
            if not m:
                await self.send_tagged(tag, 'BAD', 'Invalid UID FETCH arguments')
                return
            seq_str = m.group(1)
            items_str = m.group(2)
            indices = self._parse_sequence_set(seq_str, is_uid=True)
            await self._do_fetch(tag, indices, items_str, is_uid=True)
        elif subcmd == 'SEARCH':
            self._selected_messages = self.store.read_messages(self.selected_folder)
            await self._do_search(tag, subargs, is_uid=True)
        elif subcmd == 'STORE':
            # Reject all flag changes
            await self.send_tagged(tag, 'NO', 'Flag changes not permitted')
        elif subcmd == 'COPY':
            await self.send_tagged(tag, 'NO', 'COPY not permitted')
        else:
            await self.send_tagged(tag, 'BAD', f'Unknown UID subcommand {subcmd}')

    async def _do_fetch(self, tag, indices, items_str, is_uid=False):
        items_upper = items_str.upper()

        for idx in indices:
            if idx < 0 or idx >= len(self._selected_messages):
                continue
            entry = self._selected_messages[idx]
            msg = entry['msg']
            raw = entry['raw']
            seq = entry['seq']
            uid = entry['uid']

            parts = []

            if is_uid or 'UID' in items_upper:
                parts.append(f'UID {uid}')

            if 'FLAGS' in items_upper:
                parts.append('FLAGS (\\Seen)')

            if 'INTERNALDATE' in items_upper:
                date = msg.get('Date', '')
                try:
                    parsed = email.utils.parsedate_to_datetime(date)
                    idate = parsed.strftime('%d-%b-%Y %H:%M:%S %z')
                except Exception:
                    idate = '01-Jan-2025 00:00:00 +0000'
                parts.append(f'INTERNALDATE "{idate}"')

            if 'RFC822.SIZE' in items_upper or 'BODY' in items_upper or 'RFC822' in items_upper:
                parts.append(f'RFC822.SIZE {len(raw)}')

            if 'ENVELOPE' in items_upper:
                parts.append(f'ENVELOPE {self._make_envelope(msg)}')

            if re.search(r'BODY\.PEEK\[HEADER\]|BODY\[HEADER\]', items_upper):
                header_end = raw.find(b'\n\n')
                if header_end == -1:
                    header_end = raw.find(b'\r\n\r\n')
                if header_end == -1:
                    header_bytes = raw
                else:
                    header_bytes = raw[:header_end + 2]
                parts.append(f'BODY[HEADER] {{{len(header_bytes)}}}\r\n'.encode().decode('ascii', errors='replace'))
                await self.send(f'* {seq} FETCH ({" ".join(parts[:-1])} '
                                f'BODY[HEADER] {{{len(header_bytes)}}}')
                await self.send_bytes(header_bytes)
                await self.send(')')
                continue

            if re.search(r'BODY\.PEEK\[HEADER\.FIELDS', items_upper) or \
               re.search(r'BODY\[HEADER\.FIELDS', items_upper):
                # Extract requested fields
                fm = re.search(r'HEADER\.FIELDS\s*\(([^)]+)\)', items_upper)
                if fm:
                    fields = fm.group(1).split()
                    header_lines = []
                    for field in fields:
                        val = msg.get(field, '')
                        if val:
                            header_lines.append(f'{field}: {val}')
                    header_str = '\r\n'.join(header_lines) + '\r\n\r\n'
                    header_bytes = header_str.encode('utf-8')
                    field_spec = f'HEADER.FIELDS ({fm.group(1)})'
                    await self.send(f'* {seq} FETCH ({" ".join(parts)} '
                                    f'BODY[{field_spec}] {{{len(header_bytes)}}}')
                    await self.send_bytes(header_bytes)
                    await self.send(')')
                    continue

            if re.search(r'BODY\.PEEK\[\]|BODY\[\]|RFC822(?!\.)', items_upper):
                key = 'BODY[]' if 'BODY' in items_upper else 'RFC822'
                await self.send(f'* {seq} FETCH ({" ".join(parts)} '
                                f'{key} {{{len(raw)}}}')
                await self.send_bytes(raw)
                await self.send(')')
                continue

            if 'BODYSTRUCTURE' in items_upper or \
               (re.search(r'\bBODY\b', items_upper) and
                not re.search(r'BODY[\.\[]', items_upper)):
                bs = self._make_bodystructure(msg)
                key = 'BODYSTRUCTURE' if 'BODYSTRUCTURE' in items_upper else 'BODY'
                parts.append(f'{key} {bs}')

            if parts:
                await self.send(f'* {seq} FETCH ({" ".join(parts)})')

        await self.send_tagged(tag, 'OK', 'FETCH completed')

    def _make_envelope(self, msg):
        """Build a minimal IMAP ENVELOPE response."""
        def q(s):
            if s is None:
                return 'NIL'
            s = str(s).replace('\\', '\\\\').replace('"', '\\"')
            return f'"{s}"'

        date = q(msg.get('Date', ''))
        subject = q(msg.get('Subject', ''))
        from_h = q(msg.get('From', ''))
        to_h = q(msg.get('To', ''))
        mid = q(msg.get('Message-ID', ''))
        irt = q(msg.get('In-Reply-To', ''))
        refs = q(msg.get('References', ''))

        # Simplified: just put display strings, not full address structures
        def addr_list(header_val):
            if not header_val or header_val == 'NIL':
                return 'NIL'
            name, addr = email.utils.parseaddr(
                header_val.strip('"') if header_val.startswith('"') else header_val
            )
            local = addr.split('@')[0] if '@' in addr else addr
            domain = addr.split('@')[1] if '@' in addr else 'draftbbs'
            return f'(({q(name)} NIL {q(local)} {q(domain)}))'

        from_l = addr_list(msg.get('From', ''))
        sender_l = from_l
        reply_to_l = from_l
        to_l = addr_list(msg.get('To', ''))
        cc_l = 'NIL'
        bcc_l = 'NIL'

        return (f'({date} {subject} {from_l} {sender_l} {reply_to_l} '
                f'{to_l} {cc_l} {bcc_l} {irt} {mid})')

    def _make_bodystructure(self, msg):
        """Minimal BODYSTRUCTURE."""
        ct = msg.get_content_type() or 'text/plain'
        maintype, subtype = ct.split('/', 1) if '/' in ct else (ct, 'plain')
        charset = msg.get_content_charset() or 'utf-8'
        size = len(msg.get_payload(decode=True) or b'')
        lines = len((msg.get_payload(decode=True) or b'').split(b'\n'))
        return f'("{maintype}" "{subtype}" ("charset" "{charset}") NIL NIL "7bit" {size} {lines})'

    async def _do_search(self, tag, criteria, is_uid=False):
        """Minimal SEARCH: return all messages."""
        msgs = self._selected_messages
        results = []
        for entry in msgs:
            results.append(str(entry['uid'] if is_uid else entry['seq']))
        if results:
            await self.send(f'* SEARCH {" ".join(results)}')
        else:
            await self.send('* SEARCH')
        await self.send_tagged(tag, 'OK', 'SEARCH completed')

    def _parse_sequence_set(self, seq_str: str, is_uid=False) -> list[int]:
        """Parse IMAP sequence set like '1:*', '1,3,5', '1:3' into 0-based indices."""
        total = len(self._selected_messages)
        if total == 0:
            return []

        indices = set()
        for part in seq_str.split(','):
            part = part.strip()
            if ':' in part:
                start_s, end_s = part.split(':', 1)
                start = total if start_s == '*' else int(start_s)
                end = total if end_s == '*' else int(end_s)
                if start > end:
                    start, end = end, start
                for i in range(start, end + 1):
                    if is_uid:
                        # UID matches directly
                        for j, e in enumerate(self._selected_messages):
                            if e['uid'] == i:
                                indices.add(j)
                    else:
                        if 1 <= i <= total:
                            indices.add(i - 1)
            else:
                n = total if part == '*' else int(part)
                if is_uid:
                    for j, e in enumerate(self._selected_messages):
                        if e['uid'] == n:
                            indices.add(j)
                else:
                    if 1 <= n <= total:
                        indices.add(n - 1)
        return sorted(indices)

    async def cmd_SEARCH(self, tag, args, line):
        if self.state != 'SELECTED':
            await self.send_tagged(tag, 'NO', 'No mailbox selected')
            return
        self._selected_messages = self.store.read_messages(self.selected_folder)
        await self._do_search(tag, args, is_uid=False)

    async def cmd_APPEND(self, tag, args, line):
        """Handle APPEND - this is how drafts (posts) arrive."""
        if self.state == 'NOT_AUTHENTICATED':
            await self.send_tagged(tag, 'NO', 'Not authenticated')
            return

        # Parse: "folder" (\flags) {size}
        # or: "folder" {size}
        m = re.match(r'"?([^"]*)"?\s*(?:\([^)]*\)\s*)?(?:"[^"]*"\s*)?\{(\d+)\}', args)
        if not m:
            # Try without literal - shouldn't happen normally
            await self.send_tagged(tag, 'BAD', 'Invalid APPEND arguments')
            return

        target_folder_raw = m.group(1)
        literal_size = int(m.group(2))

        # Send continuation
        await self.send('+ Ready for literal data')

        # Read literal
        msg_data = await self.reader.readexactly(literal_size)
        # Read trailing CRLF
        await self.reader.readline()

        # Process the message
        await self._process_incoming(tag, target_folder_raw, msg_data)

    async def cmd_IDLE(self, tag, args, line):
        """Minimal IDLE support."""
        await self.send('+ idling')
        # Wait for DONE
        while True:
            data = await self.reader.readline()
            if not data:
                return
            if data.strip().upper() == b'DONE':
                break
        await self.send_tagged(tag, 'OK', 'IDLE terminated')

    async def cmd_STORE(self, tag, args, line):
        """Reject all flag changes."""
        await self.send_tagged(tag, 'NO', 'Flag changes not permitted on this BBS')

    async def cmd_EXPUNGE(self, tag, args, line):
        await self.send_tagged(tag, 'NO', 'Direct deletion not permitted. Use /delete command.')

    async def cmd_COPY(self, tag, args, line):
        await self.send_tagged(tag, 'NO', 'COPY not permitted')

    async def cmd_MOVE(self, tag, args, line):
        await self.send_tagged(tag, 'NO', 'MOVE not permitted')

    async def cmd_CREATE(self, tag, args, line):
        folder = args.strip().strip('"')
        self.store.ensure_board(folder)
        await self.send_tagged(tag, 'OK', f'Board "{folder}" created')

    async def cmd_DELETE(self, tag, args, line):
        await self.send_tagged(tag, 'NO', 'Folder deletion not permitted')

    async def cmd_RENAME(self, tag, args, line):
        await self.send_tagged(tag, 'NO', 'Folder rename not permitted')

    # ─── Message Processing Logic ────────────────────────────────────────

    async def _process_incoming(self, tag, target_folder_raw, msg_data: bytes):
        """Process an APPENDed draft message.

        This is the heart of the BBS logic:
        1. Parse From for identity
        2. Rewrite From to tripcode form
        3. Detect board from Subject
        4. Check if it's a delete command
        5. Route to appropriate mbox
        """
        try:
            msg = email.message_from_bytes(msg_data,
                                           policy=email.policy.compat32)
        except Exception as e:
            await self.send_tagged(tag, 'BAD', f'Invalid message: {e}')
            return

        # ── Parse identity ──
        from_raw = msg.get('From', 'anonymous')
        username, password = parse_from_identity(from_raw)
        display_from = make_display_from(username, password)

        # ── Detect board from Subject ──
        subject = msg.get('Subject', '')
        board = detect_board(subject)

        if not board:
            # No board tag found - reject or default
            await self.send_tagged(tag, 'NO',
                                   'No board tag [版面] found in Subject. '
                                   'Use e.g. [水区] in your subject.')
            return

        # Ensure board exists
        self.store.ensure_board(board)

        # ── Check for delete command ──
        body = get_text_body(msg)

        if is_delete_command(body):
            await self._handle_delete(tag, msg, username, password,
                                      display_from, board)
            return

        # ── Normal post or reply ──

        # Rewrite From
        del msg['From']
        msg['From'] = display_from

        # Rewrite Message-ID (privacy: don't leak client's ID)
        if 'Message-ID' in msg:
            del msg['Message-ID']
        msg['Message-ID'] = generate_message_id()

        # Ensure Date
        if not msg.get('Date'):
            msg['Date'] = email.utils.formatdate(localtime=True)

        # Preserve In-Reply-To and References for threading
        # (These should already be set by the client's "Reply")

        # Append to board mbox
        self.store.append_message(board, msg)

        log.info(f"POST by {display_from} to [{board}]: {subject}")
        await self.send_tagged(tag, 'OK',
                               f'[APPENDUID 1 1] Posted to [{board}]')

    async def _handle_delete(self, tag, msg, username, password,
                             display_from, board):
        """Process a delete command."""
        # Need password for deletion
        if not password:
            await self.send_tagged(tag, 'NO',
                                   'Delete requires identity: set From to username#password')
            return

        # Find target message via In-Reply-To
        target_msgid = (msg.get('In-Reply-To') or '').strip()
        if not target_msgid:
            # Try References (last one)
            refs = (msg.get('References') or '').strip()
            if refs:
                target_msgid = refs.split()[-1].strip()

        if not target_msgid:
            await self.send_tagged(tag, 'NO',
                                   'Delete: no target message. Reply to the post you want to delete.')
            return

        # Find the target message
        result = self.store.find_message_by_id(target_msgid)
        if not result:
            await self.send_tagged(tag, 'NO',
                                   f'Message {target_msgid} not found')
            return

        target_board, target_msg = result

        # Check identity: does our tripcode match the target's From?
        target_from = target_msg.get('From', '')
        target_identity = extract_display_identity(target_from)
        my_identity = display_from

        if target_identity != my_identity:
            # Auth failed! Post an "auth failed" notice to the board
            log.warning(f"DELETE auth failed: {my_identity} tried to delete "
                        f"post by {target_identity}")

            # Build an auth-failed message
            fail_msg = email.message.Message()
            fail_msg['From'] = 'SYSTEM!draftbbs'
            fail_msg['Subject'] = (f'[{target_board}] '
                                   f'Authentication failed: delete attempt')
            fail_msg['Date'] = email.utils.formatdate(localtime=True)
            fail_msg['Message-ID'] = generate_message_id()
            fail_msg['In-Reply-To'] = target_msgid

            fail_body = (
                f"Authentication failed for delete request.\n"
                f"Attempted by: {my_identity}\n"
                f"Target post by: {target_identity}\n"
                f"Target Message-ID: {target_msgid}\n"
            )
            fail_msg.set_payload(fail_body, charset='utf-8')

            self.store.append_message(target_board, fail_msg)

            await self.send_tagged(tag, 'NO',
                                   'Authentication failed. Identity mismatch. '
                                   'This attempt has been logged.')
            return

        # Auth OK - delete the target
        deleted = self.store.delete_by_message_id(target_board, target_msgid)
        if deleted:
            log.info(f"DELETE by {my_identity}: {target_msgid} from [{target_board}]")
            await self.send_tagged(tag, 'OK',
                                   f'Message deleted from [{target_board}]')
        else:
            await self.send_tagged(tag, 'NO', 'Message not found for deletion')


# ─── Server ─────────────────────────────────────────────────────────────────

class DraftBBSServer:
    def __init__(self, data_dir: str, host: str, port: int, boards: list[str]):
        self.store = MboxStore(data_dir, boards)
        self.host = host
        self.port = port
        self._init_welcome()

    def _init_welcome(self):
        """Create welcome message in 公告 if empty."""
        msgs = self.store.read_messages('公告')
        if msgs:
            return

        welcome = email.message.Message()
        welcome['From'] = 'SysOp!SYSTEM'
        welcome['Subject'] = '[公告] Welcome to Draft BBS'
        welcome['Date'] = email.utils.formatdate(localtime=True)
        welcome['Message-ID'] = '<welcome@draftbbs>'

        body = """\
═══════════════════════════════════════
        Welcome to Draft BBS
       「保存草稿即可发帖」
═══════════════════════════════════════

发帖方法:
  1. 新建邮件 (New Draft / 写邮件)
  2. From 设为:  你的昵称#你的密码
     例如: scateu#passw0rd
  3. Subject 写: [版面] 标题
     例如: [水区] 今天天气不错
  4. 写完内容, 保存草稿(Save Draft)即可

回帖:
  直接点 Reply, 然后保存草稿

删帖:
  回复要删的帖子, 正文第一行写 /delete
  From 必须与原帖相同 (用户名#密码)

你的身份标识 (tripcode) 会自动生成:
  scateu#passw0rd -> scateu!C200SBxq
  同一 昵称+密码 永远生成相同标识

版面列表:
  [公告]   系统公告
  [水区]   灌水闲聊
  [技术]   技术讨论
  [随机]   随机内容

备份: 用任意IMAP客户端即可同步全站内容
管理: SSH登录后用 alpine/vim 直接编辑 mbox 文件
"""
        welcome.set_payload(body, charset='utf-8')
        self.store.append_message('公告', welcome)
        log.info("Created welcome message in 公告")

    async def handle_client(self, reader, writer):
        session = IMAPSession(reader, writer, self.store)
        await session.run()

    async def start(self):
        server = await asyncio.start_server(
            self.handle_client, self.host, self.port
        )
        addrs = ', '.join(str(s.getsockname()) for s in server.sockets)
        log.info(f'Draft BBS listening on {addrs}')
        log.info(f'Data directory: {self.store.data_dir}')
        log.info(f'Boards: {", ".join(self.store.boards)}')

        async with server:
            await server.serve_forever()


def main():
    parser = argparse.ArgumentParser(
        description='Draft BBS - 4chan over IMAP',
        formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog="""
Examples:
  %(prog)s                          # Default: port 1143, ./bbs_data/
  %(prog)s -p 143 -d /var/bbs       # Production
  %(prog)s -b 水区 技术 随机 创意    # Custom boards

Connect with any IMAP email client:
  Host: localhost  Port: 1143
  Username: anything  Password: anything
  Save a draft to post!
        """
    )
    parser.add_argument('-p', '--port', type=int, default=DEFAULT_PORT,
                        help=f'IMAP port (default: {DEFAULT_PORT})')
    parser.add_argument('-H', '--host', default='0.0.0.0',
                        help='Listen address (default: 0.0.0.0)')
    parser.add_argument('-d', '--data-dir', default='./bbs_data',
                        help='Data directory for mbox files (default: ./bbs_data)')
    parser.add_argument('-b', '--boards', nargs='+', default=DEFAULT_BOARDS,
                        help=f'Board names (default: {" ".join(DEFAULT_BOARDS)})')
    parser.add_argument('-v', '--verbose', action='store_true',
                        help='Verbose logging')
    parser.add_argument('--salt', default=None,
                        help='Salt for tripcode (default: $BBS_SALT or "draftbbs2025")')

    args = parser.parse_args()

    logging.basicConfig(
        level=logging.DEBUG if args.verbose else logging.INFO,
        format='%(asctime)s %(name)s %(levelname)s %(message)s',
        datefmt='%H:%M:%S'
    )

    if args.salt:
        global SALT
        SALT = args.salt

    server = DraftBBSServer(
        data_dir=args.data_dir,
        host=args.host,
        port=args.port,
        boards=args.boards,
    )

    try:
        asyncio.run(server.start())
    except KeyboardInterrupt:
        log.info('Shutting down')


if __name__ == '__main__':
    main()