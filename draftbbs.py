#!/usr/bin/env python3
"""
Draft BBS - 4chan over IMAP
Folder names use IMAP Modified UTF-7 encoding (RFC 3501 Section 5.1.3)
Save a draft to post. Reply to reply. /delete to delete.
"""

import asyncio
import argparse
import email
import email.header
import email.utils
import email.policy
import email.mime.text
import hashlib
import base64
import fcntl
import html as html_module
import logging
import mailbox
import os
import re
import sys
import time
import uuid
from pathlib import Path
from typing import Optional

log = logging.getLogger('draftbbs')

DEFAULT_PORT = 1143
SALT = os.environ.get('BBS_SALT', 'draftbbs2025')
DEFAULT_BOARDS = ['公告', '水区', '技术', '随机']
DRAFTS_FOLDER = 'Drafts'

REPLY_PREFIXES = re.compile(
    r'^(Re|RE|回复|Fwd|FW|转发|Aw|Sv|Vs)\s*[:：]\s*',
    re.IGNORECASE
)
BOARD_TAG_RE = re.compile(r'\[([^\]]+)\]')


# ─── IMAP Modified UTF-7 encoding (RFC 3501 Section 5.1.3) ──────────────────

def imap_utf7_encode(s: str) -> str:
    """Encode a unicode string to IMAP Modified UTF-7.
    Printable ASCII (0x20-0x7e) except '&' pass through.
    '&' becomes '&-'. Non-ASCII uses &<modified-base64>- with ',' instead of '/'.
    """
    result = []
    non_ascii_buf = []

    def flush_non_ascii():
        if not non_ascii_buf:
            return
        utf16 = ''.join(non_ascii_buf).encode('utf-16-be')
        b64 = base64.b64encode(utf16).decode('ascii')
        b64 = b64.replace('/', ',').rstrip('=')
        result.append('&')
        result.append(b64)
        result.append('-')
        non_ascii_buf.clear()

    for ch in s:
        if ch == '&':
            flush_non_ascii()
            result.append('&-')
        elif 0x20 <= ord(ch) <= 0x7e:
            flush_non_ascii()
            result.append(ch)
        else:
            non_ascii_buf.append(ch)

    flush_non_ascii()
    return ''.join(result)


def imap_utf7_decode(s: str) -> str:
    """Decode IMAP Modified UTF-7 back to unicode string."""
    result = []
    i = 0
    while i < len(s):
        if s[i] == '&':
            if i + 1 < len(s) and s[i + 1] == '-':
                result.append('&')
                i += 2
            else:
                j = s.index('-', i + 1)
                b64_mod = s[i + 1:j]
                b64_std = b64_mod.replace(',', '/')
                pad = (4 - len(b64_std) % 4) % 4
                b64_std += '=' * pad
                utf16 = base64.b64decode(b64_std)
                result.append(utf16.decode('utf-16-be'))
                i = j + 1
        else:
            result.append(s[i])
            i += 1
    return ''.join(result)


# ─── HTML to Plain Text ─────────────────────────────────────────────────────

def html_to_text(html_str: str) -> str:
    text = html_str
    text = re.sub(r'<br\s*/?\s*>', '\n', text, flags=re.IGNORECASE)
    text = re.sub(r'</p>', '\n', text, flags=re.IGNORECASE)
    text = re.sub(r'</div>', '\n', text, flags=re.IGNORECASE)
    text = re.sub(r'</li>', '\n', text, flags=re.IGNORECASE)
    text = re.sub(r'</tr>', '\n', text, flags=re.IGNORECASE)
    text = re.sub(r'</blockquote>', '\n', text, flags=re.IGNORECASE)
    text = re.sub(r'<blockquote[^>]*>', '> ', text, flags=re.IGNORECASE)
    text = re.sub(r'<[^>]+>', '', text)
    text = html_module.unescape(text)
    lines = [line.strip() for line in text.splitlines()]
    result = []
    blank_count = 0
    for line in lines:
        if not line:
            blank_count += 1
            if blank_count <= 2:
                result.append('')
        else:
            blank_count = 0
            result.append(line)
    return '\n'.join(result).strip()


# ─── Tripcode / Identity ────────────────────────────────────────────────────

def parse_from_identity(from_str: str) -> tuple[str, Optional[str]]:
    name, addr = email.utils.parseaddr(from_str)
    raw = name.strip() if name.strip() else (addr.split('@')[0] if addr else from_str.strip())
    raw = raw.strip().strip('"').strip("'").strip()
    if '#' in raw:
        username, password = raw.split('#', 1)
        return username.strip(), password.strip()
    return raw, None


def make_tripcode(username: str, password: str) -> str:
    """URL-safe tripcode: alphanumeric only, 8 chars."""
    raw = f"{SALT}||{username}||{password}".encode('utf-8')
    h = hashlib.sha256(raw).digest()
    b64 = base64.urlsafe_b64encode(h).decode('ascii').rstrip('=')
    clean = re.sub(r'[^A-Za-z0-9]', '', b64)
    return clean[:8]


def make_display_from(username: str, password: Optional[str]) -> str:
    if password:
        tc = make_tripcode(username, password)
        return f"{username}!{tc}"
    return f"{username}!anonymous"


def extract_display_identity(from_str: str) -> Optional[str]:
    name, addr = email.utils.parseaddr(from_str)
    raw = name.strip() if name.strip() else (addr.split('@')[0] if addr else from_str.strip())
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
    prev = None
    s = subject.strip()
    while s != prev:
        prev = s
        s = REPLY_PREFIXES.sub('', s).strip()
    return s


def decode_header_value(raw: str) -> str:
    decoded_parts = email.header.decode_header(raw)
    result = ''
    for part, charset in decoded_parts:
        if isinstance(part, bytes):
            result += part.decode(charset or 'utf-8', errors='replace')
        else:
            result += part
    return result


def detect_board(subject: str) -> Optional[str]:
    clean = strip_reply_prefixes(subject)
    m = BOARD_TAG_RE.search(clean)
    if m:
        return m.group(1).strip()
    return None


def get_text_body(msg: email.message.Message) -> str:
    text_plain = None
    text_html = None

    if msg.is_multipart():
        for part in msg.walk():
            ct = part.get_content_type()
            payload = part.get_payload(decode=True)
            if not payload:
                continue
            charset = part.get_content_charset() or 'utf-8'
            decoded = payload.decode(charset, errors='replace')
            if ct == 'text/plain' and text_plain is None:
                text_plain = decoded
            elif ct == 'text/html' and text_html is None:
                text_html = decoded
    else:
        ct = msg.get_content_type()
        payload = msg.get_payload(decode=True)
        if payload:
            charset = msg.get_content_charset() or 'utf-8'
            decoded = payload.decode(charset, errors='replace')
            if ct == 'text/plain':
                text_plain = decoded
            elif ct == 'text/html':
                text_html = decoded

    if text_plain:
        return text_plain
    if text_html:
        return html_to_text(text_html)
    return ''


def build_plain_message(headers: dict, body: str) -> email.message.Message:
    """Build a text/plain message with manually base64-encoded body."""
    msg = email.message.Message()
    msg['MIME-Version'] = '1.0'
    msg['Content-Type'] = 'text/plain; charset="utf-8"'
    msg['Content-Transfer-Encoding'] = 'base64'
    for key, val in headers.items():
        if key.lower() in ('content-type', 'content-transfer-encoding', 'mime-version'):
            continue
        if key in msg:
            del msg[key]
        msg[key] = val
    encoded = base64.b64encode(body.encode('utf-8')).decode('ascii')
    msg._payload = encoded
    return msg


def is_delete_command(body: str) -> bool:
    for line in body.splitlines():
        stripped = line.strip()
        if not stripped:
            continue
        return bool(re.match(
            r'^/(delete|remove|del|删除)\s*$',
            stripped, re.IGNORECASE
        ))
    return False


# ─── Event Bus ───────────────────────────────────────────────────────────────

class EventBus:
    def __init__(self):
        self._subscribers: dict[str, set] = {}

    def subscribe(self, folder: str, session):
        if folder not in self._subscribers:
            self._subscribers[folder] = set()
        self._subscribers[folder].add(session)

    def unsubscribe(self, folder: str, session):
        if folder in self._subscribers:
            self._subscribers[folder].discard(session)

    def unsubscribe_all(self, session):
        for folder in list(self._subscribers):
            self._subscribers[folder].discard(session)

    async def notify_change(self, folder: str, source_session=None):
        if folder not in self._subscribers:
            return
        for session in list(self._subscribers[folder]):
            if session is source_session:
                continue
            try:
                await session.on_folder_changed(folder)
            except Exception:
                pass


# ─── mbox Manager ───────────────────────────────────────────────────────────

class MboxStore:
    def __init__(self, data_dir: str, boards: list[str]):
        self.data_dir = Path(data_dir)
        self.data_dir.mkdir(parents=True, exist_ok=True)
        self.boards = list(boards)
        self.events = EventBus()

        for board in self.boards:
            p = self._mbox_path(board)
            if not p.exists():
                p.touch()
        drafts_path = self._mbox_path(DRAFTS_FOLDER)
        if not drafts_path.exists():
            drafts_path.touch()

    def ensure_board(self, board: str):
        if board not in self.boards:
            self.boards.append(board)
            p = self._mbox_path(board)
            if not p.exists():
                p.touch()

    def _mbox_path(self, folder: str) -> Path:
        safe = re.sub(r'[^\w\u4e00-\u9fff\-]', '_', folder)
        return self.data_dir / f"{safe}.mbox"

    def _lock_path(self, folder: str) -> Path:
        safe = re.sub(r'[^\w\u4e00-\u9fff\-]', '_', folder)
        return self.data_dir / f".{safe}.lock"

    def list_folders(self) -> list[str]:
        return [DRAFTS_FOLDER] + sorted(self.boards)

    def count_messages(self, folder: str) -> int:
        path = self._mbox_path(folder)
        if not path.exists():
            return 0
        with _FileLock(self._lock_path(folder)):
            mbox = mailbox.mbox(str(path))
            try:
                count = len(mbox)
            finally:
                mbox.close()
        return count

    def read_messages(self, folder: str) -> list[dict]:
        path = self._mbox_path(folder)
        if not path.exists():
            return []
        results = []
        with _FileLock(self._lock_path(folder)):
            mbox = mailbox.mbox(str(path))
            try:
                for i, (key, msg) in enumerate(mbox.items()):
                    raw = msg.as_bytes(unixfrom=False)
                    # Normalize to CRLF for IMAP
                    raw = raw.replace(b'\r\n', b'\n').replace(b'\n', b'\r\n')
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
        for board in self.boards:
            path = self._mbox_path(board)
            if not path.exists():
                continue
            with _FileLock(self._lock_path(board)):
                mbox = mailbox.mbox(str(path))
                try:
                    for key, msg in mbox.items():
                        if msg.get('Message-ID', '').strip() == message_id.strip():
                            return (board, email.message_from_bytes(msg.as_bytes()))
                finally:
                    mbox.close()
        return None


class _FileLock:
    def __init__(self, path: Path):
        self.path = path

    def __enter__(self):
        self.fd = open(self.path, 'w')
        fcntl.flock(self.fd, fcntl.LOCK_EX)
        return self

    def __exit__(self, *args):
        fcntl.flock(self.fd, fcntl.LOCK_UN)
        self.fd.close()


# ─── IMAP Protocol Reader ───────────────────────────────────────────────────

class IMAPReader:
    def __init__(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter):
        self.reader = reader
        self.writer = writer

    async def read_command(self) -> Optional[tuple[str, bytes]]:
        first_line = await self.reader.readline()
        if not first_line:
            return None
        accumulated = first_line
        line = first_line
        while True:
            line_str = line.decode('utf-8', errors='replace').rstrip('\r\n')
            m = re.search(r'\{(\d+)(\+?)\}\s*$', line_str)
            if not m:
                break
            literal_size = int(m.group(1))
            is_literal_plus = m.group(2) == '+'
            if not is_literal_plus:
                self.writer.write(b'+ Ready for literal data\r\n')
                await self.writer.drain()
            literal_data = await self.reader.readexactly(literal_size)
            accumulated += literal_data
            line = await self.reader.readline()
            if not line:
                break
            accumulated += line
        first_line_str = first_line.decode('utf-8', errors='replace').rstrip('\r\n')
        return (first_line_str, accumulated)


# ─── IMAP Session ────────────────────────────────────────────────────────────

class IMAPSession:
    def __init__(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter,
                 store: MboxStore):
        self.raw_reader = reader
        self.writer = writer
        self.imap_reader = IMAPReader(reader, writer)
        self.store = store
        self.state = 'NOT_AUTHENTICATED'
        self.selected_folder: Optional[str] = None
        self._selected_messages: list[dict] = []
        self._known_count: int = 0
        self.peer = writer.get_extra_info('peername')
        self._idle_event: Optional[asyncio.Event] = None
        self._folder_dirty = False

    def _encode_folder(self, name: str) -> str:
        """Encode folder name for IMAP wire protocol using Modified UTF-7."""
        return imap_utf7_encode(name)

    def _decode_folder(self, encoded: str) -> str:
        """Decode folder name from IMAP wire protocol."""
        try:
            return imap_utf7_decode(encoded)
        except Exception:
            return encoded

    async def run(self):
        log.info(f"Connection from {self.peer}")
        await self.send_untagged('OK', 'Draft BBS ready - save a draft to post!')
        try:
            while True:
                result = await self.imap_reader.read_command()
                if result is None:
                    break
                first_line, full_data = result
                if not first_line.strip():
                    continue
                log.debug(f"C: {first_line}")
                await self.handle_command(first_line, full_data)
        except (asyncio.IncompleteReadError, ConnectionResetError, BrokenPipeError):
            pass
        finally:
            self.store.events.unsubscribe_all(self)
            log.info(f"Disconnected {self.peer}")
            try:
                self.writer.close()
            except Exception:
                pass

    async def on_folder_changed(self, folder: str):
        if self.selected_folder == folder:
            self._folder_dirty = True
            if self._idle_event:
                self._idle_event.set()

    async def _sync_folder(self):
        if not self.selected_folder:
            return
        new_messages = self.store.read_messages(self.selected_folder)
        new_count = len(new_messages)
        old_count = self._known_count

        if new_count != old_count:
            if new_count < old_count:
                old_ids = [m['msg'].get('Message-ID', '') for m in self._selected_messages]
                new_ids = set(m['msg'].get('Message-ID', '') for m in new_messages)
                expunged = []
                for i, mid in enumerate(old_ids):
                    if mid not in new_ids:
                        expunged.append(i + 1)
                for seq in reversed(sorted(expunged)):
                    await self.send(f'* {seq} EXPUNGE')

            await self.send(f'* {new_count} EXISTS')
            self._selected_messages = new_messages
            self._known_count = new_count
            self._folder_dirty = False
        elif self._folder_dirty:
            self._selected_messages = new_messages
            self._folder_dirty = False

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

    async def handle_command(self, first_line: str, full_data: bytes):
        parts = first_line.split(None, 2)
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
                await handler(tag, args, first_line, full_data)
            except Exception as e:
                log.exception(f"Error handling {cmd}")
                await self.send_tagged(tag, 'BAD', f'Internal error: {e}')
        else:
            await self.send_tagged(tag, 'BAD', f'Unknown command {cmd}')

    async def cmd_CAPABILITY(self, tag, args, line, full_data):
        await self.send_untagged('CAPABILITY', 'IMAP4rev1 LITERAL+ IDLE NAMESPACE')
        await self.send_tagged(tag, 'OK', 'CAPABILITY completed')

    async def cmd_NOOP(self, tag, args, line, full_data):
        if self.selected_folder:
            await self._sync_folder()
        await self.send_tagged(tag, 'OK', 'NOOP completed')

    async def cmd_LOGOUT(self, tag, args, line, full_data):
        self.store.events.unsubscribe_all(self)
        await self.send_untagged('BYE', 'Draft BBS logging out')
        await self.send_tagged(tag, 'OK', 'LOGOUT completed')
        self.writer.close()

    async def cmd_LOGIN(self, tag, args, line, full_data):
        self.state = 'AUTHENTICATED'
        await self.send_tagged(tag, 'OK', 'LOGIN completed. Welcome to Draft BBS!')

    async def cmd_AUTHENTICATE(self, tag, args, line, full_data):
        await self.send_tagged(tag, 'NO', 'Use LOGIN instead')

    async def cmd_NAMESPACE(self, tag, args, line, full_data):
        await self.send('* NAMESPACE (("" "/")) NIL NIL')
        await self.send_tagged(tag, 'OK', 'NAMESPACE completed')

    async def cmd_ID(self, tag, args, line, full_data):
        await self.send('* ID NIL')
        await self.send_tagged(tag, 'OK', 'ID completed')

    async def cmd_ENABLE(self, tag, args, line, full_data):
        await self.send_tagged(tag, 'OK', 'ENABLE completed')

    async def cmd_LIST(self, tag, args, line, full_data):
        if self.state == 'NOT_AUTHENTICATED':
            await self.send_tagged(tag, 'NO', 'Not authenticated')
            return
        folders = self.store.list_folders()
        for f in folders:
            enc = self._encode_folder(f)
            if f == DRAFTS_FOLDER:
                await self.send(f'* LIST (\\Drafts \\NoInferiors) "/" "{enc}"')
            else:
                await self.send(f'* LIST (\\NoInferiors) "/" "{enc}"')
        await self.send('* LIST (\\NoInferiors) "/" "INBOX"')
        await self.send_tagged(tag, 'OK', 'LIST completed')

    async def cmd_LSUB(self, tag, args, line, full_data):
        if self.state == 'NOT_AUTHENTICATED':
            await self.send_tagged(tag, 'NO', 'Not authenticated')
            return
        folders = self.store.list_folders()
        for f in folders:
            enc = self._encode_folder(f)
            await self.send(f'* LSUB () "/" "{enc}"')
        await self.send('* LSUB () "/" "INBOX"')
        await self.send_tagged(tag, 'OK', 'LSUB completed')

    async def cmd_SUBSCRIBE(self, tag, args, line, full_data):
        await self.send_tagged(tag, 'OK', 'SUBSCRIBE completed')

    async def cmd_UNSUBSCRIBE(self, tag, args, line, full_data):
        await self.send_tagged(tag, 'OK', 'UNSUBSCRIBE completed')

    async def cmd_STATUS(self, tag, args, line, full_data):
        if self.state == 'NOT_AUTHENTICATED':
            await self.send_tagged(tag, 'NO', 'Not authenticated')
            return
        m = re.match(r'"?([^"]*)"?\s*\(([^)]+)\)', args)
        if not m:
            await self.send_tagged(tag, 'BAD', 'Invalid STATUS arguments')
            return
        folder_encoded = m.group(1)
        items_str = m.group(2).upper()
        folder = self._resolve_folder(folder_encoded)
        count = self.store.count_messages(folder)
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
            parts.append('UIDVALIDITY 1')
        await self.send(f'* STATUS "{folder_encoded}" ({" ".join(parts)})')
        await self.send_tagged(tag, 'OK', 'STATUS completed')

    def _resolve_folder(self, name: str) -> str:
        """Resolve wire-format folder name to internal name.
        Accepts both raw UTF-8 and Modified UTF-7 encoded names.
        """
        decoded = self._decode_folder(name)

        if decoded.upper() == 'INBOX':
            return '公告'

        # Exact match
        for f in self.store.list_folders():
            if f == decoded:
                return f
            if f == name:
                return f

        # Case-insensitive
        for f in self.store.list_folders():
            if f.lower() == decoded.lower():
                return f
            if f.lower() == name.lower():
                return f

        return decoded

    async def cmd_SELECT(self, tag, args, line, full_data):
        await self._select_folder(tag, args, readonly=False)

    async def cmd_EXAMINE(self, tag, args, line, full_data):
        await self._select_folder(tag, args, readonly=True)

    async def _select_folder(self, tag, args, readonly=False):
        if self.state == 'NOT_AUTHENTICATED':
            await self.send_tagged(tag, 'NO', 'Not authenticated')
            return
        if self.selected_folder:
            self.store.events.unsubscribe(self.selected_folder, self)

        folder_name = args.strip().strip('"')
        folder = self._resolve_folder(folder_name)
        if folder != DRAFTS_FOLDER and folder not in self.store.boards:
            self.store.ensure_board(folder)

        self._selected_messages = self.store.read_messages(folder)
        self.selected_folder = folder
        self._known_count = len(self._selected_messages)
        self._folder_dirty = False
        self.state = 'SELECTED'
        self.store.events.subscribe(folder, self)

        count = self._known_count
        await self.send(f'* {count} EXISTS')
        await self.send('* 0 RECENT')
        await self.send('* OK [UIDVALIDITY 1]')
        await self.send(f'* OK [UIDNEXT {count + 1}]')
        await self.send('* FLAGS (\\Seen)')
        await self.send('* OK [PERMANENTFLAGS ()]')
        mode = 'READ-ONLY' if readonly else 'READ-WRITE'
        await self.send_tagged(tag, 'OK', f'[{mode}] SELECT completed')

    async def cmd_CLOSE(self, tag, args, line, full_data):
        if self.selected_folder:
            self.store.events.unsubscribe(self.selected_folder, self)
        self.selected_folder = None
        self._selected_messages = []
        self._known_count = 0
        self.state = 'AUTHENTICATED'
        await self.send_tagged(tag, 'OK', 'CLOSE completed')

    async def cmd_CHECK(self, tag, args, line, full_data):
        if self.selected_folder:
            await self._sync_folder()
        await self.send_tagged(tag, 'OK', 'CHECK completed')

    async def cmd_FETCH(self, tag, args, line, full_data):
        if self.state != 'SELECTED':
            await self.send_tagged(tag, 'NO', 'No mailbox selected')
            return
        self._selected_messages = self.store.read_messages(self.selected_folder)
        self._known_count = len(self._selected_messages)
        m = re.match(r'(\S+)\s+(.*)', args, re.DOTALL)
        if not m:
            await self.send_tagged(tag, 'BAD', 'Invalid FETCH arguments')
            return
        seq_str = m.group(1)
        items_str = m.group(2).strip()
        indices = self._parse_sequence_set(seq_str, is_uid=False)
        await self._do_fetch(tag, indices, items_str, is_uid=False)

    async def cmd_UID(self, tag, args, line, full_data):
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
            self._known_count = len(self._selected_messages)
            m = re.match(r'(\S+)\s+(.*)', subargs, re.DOTALL)
            if not m:
                await self.send_tagged(tag, 'BAD', 'Invalid UID FETCH arguments')
                return
            seq_str = m.group(1)
            items_str = m.group(2).strip()
            indices = self._parse_sequence_set(seq_str, is_uid=True)
            await self._do_fetch(tag, indices, items_str, is_uid=True)
        elif subcmd == 'SEARCH':
            self._selected_messages = self.store.read_messages(self.selected_folder)
            self._known_count = len(self._selected_messages)
            await self._do_search(tag, subargs, is_uid=True)
        elif subcmd == 'STORE':
            await self.send_tagged(tag, 'NO', 'Flag changes not permitted')
        elif subcmd == 'COPY':
            await self.send_tagged(tag, 'NO', 'COPY not permitted')
        else:
            await self.send_tagged(tag, 'BAD', f'Unknown UID subcommand {subcmd}')

    async def _do_fetch(self, tag, indices, items_raw, is_uid=False):
        items_str = items_raw.strip()
        if items_str.startswith('(') and items_str.endswith(')'):
            items_str = items_str[1:-1]
        items_upper = items_str.upper()

        if items_upper == 'ALL':
            items_upper = 'FLAGS INTERNALDATE RFC822.SIZE ENVELOPE'
        elif items_upper == 'FAST':
            items_upper = 'FLAGS INTERNALDATE RFC822.SIZE'
        elif items_upper == 'FULL':
            items_upper = 'FLAGS INTERNALDATE RFC822.SIZE ENVELOPE BODY'

        for idx in indices:
            if idx < 0 or idx >= len(self._selected_messages):
                continue
            entry = self._selected_messages[idx]
            msg = entry['msg']
            raw = entry['raw']
            seq = entry['seq']
            uid = entry['uid']

            resp_parts = []
            trailing_literal = None

            if is_uid or 'UID' in items_upper:
                resp_parts.append(f'UID {uid}')
            if 'FLAGS' in items_upper:
                resp_parts.append('FLAGS (\\Seen)')
            if 'INTERNALDATE' in items_upper:
                date = msg.get('Date', '')
                try:
                    parsed = email.utils.parsedate_to_datetime(date)
                    idate = parsed.strftime('%d-%b-%Y %H:%M:%S %z')
                except Exception:
                    idate = '01-Jan-2025 00:00:00 +0000'
                resp_parts.append(f'INTERNALDATE "{idate}"')
            if 'RFC822.SIZE' in items_upper:
                resp_parts.append(f'RFC822.SIZE {len(raw)}')
            if 'ENVELOPE' in items_upper:
                resp_parts.append(f'ENVELOPE {self._make_envelope(msg)}')

            hf_match = re.search(
                r'BODY(?:\.PEEK)?\[HEADER\.FIELDS\s*\(([^)]+)\)\]', items_upper
            )
            if hf_match:
                fields = hf_match.group(1).split()
                header_lines = []
                for field in fields:
                    val = msg.get(field, '')
                    if val:
                        header_lines.append(f'{field}: {val}')
                header_str = '\r\n'.join(header_lines) + '\r\n\r\n'
                header_bytes = header_str.encode('utf-8')
                orig_match = re.search(
                    r'(BODY(?:\.PEEK)?\[HEADER\.FIELDS\s*\([^)]+\)\])',
                    items_str, re.IGNORECASE
                )
                field_key = orig_match.group(1) if orig_match else \
                    f'BODY[HEADER.FIELDS ({hf_match.group(1)})]'
                field_key = field_key.replace('.PEEK', '').replace('.peek', '')
                trailing_literal = (field_key, header_bytes)
            elif re.search(r'BODY(?:\.PEEK)?\[HEADER\]', items_upper):
                sep_idx = raw.find(b'\r\n\r\n')
                if sep_idx == -1:
                    sep_idx = raw.find(b'\n\n')
                if sep_idx >= 0:
                    header_bytes = raw[:sep_idx + 4]
                else:
                    header_bytes = raw
                trailing_literal = ('BODY[HEADER]', header_bytes)
            elif re.search(r'BODY(?:\.PEEK)?\[\]', items_upper) or \
                 re.search(r'\bRFC822\b(?!\.)', items_upper):
                key = 'BODY[]' if 'BODY' in items_upper else 'RFC822'
                trailing_literal = (key, raw)
            elif re.search(r'BODY(?:\.PEEK)?\[TEXT\]', items_upper):
                sep_idx = raw.find(b'\r\n\r\n')
                if sep_idx == -1:
                    sep_idx = raw.find(b'\n\n')
                if sep_idx >= 0:
                    text_bytes = raw[sep_idx + 4:]
                else:
                    text_bytes = b''
                trailing_literal = ('BODY[TEXT]', text_bytes)

            if 'BODYSTRUCTURE' in items_upper:
                resp_parts.append(f'BODYSTRUCTURE {self._make_bodystructure(msg)}')
            elif re.search(r'\bBODY\b(?![\.\[])', items_upper) and not trailing_literal:
                resp_parts.append(f'BODY {self._make_bodystructure(msg)}')

            if trailing_literal:
                key, data = trailing_literal
                parts_str = ' '.join(resp_parts)
                if parts_str:
                    parts_str += ' '
                line_out = f'* {seq} FETCH ({parts_str}{key} {{{len(data)}}}\r\n'
                await self.send_bytes(line_out.encode('utf-8'))
                await self.send_bytes(data)
                await self.send(')')
            elif resp_parts:
                await self.send(f'* {seq} FETCH ({" ".join(resp_parts)})')

        await self.send_tagged(tag, 'OK', 'FETCH completed')

    def _make_envelope(self, msg):
        def q(s):
            if s is None:
                return 'NIL'
            s = str(s).replace('\\', '\\\\').replace('"', '\\"')
            return f'"{s}"'

        date = q(msg.get('Date', ''))
        subject = q(msg.get('Subject', ''))
        mid = q(msg.get('Message-ID', ''))
        irt = q(msg.get('In-Reply-To', ''))

        def addr_list(val):
            if not val:
                return 'NIL'
            name, addr = email.utils.parseaddr(val)
            if not addr:
                addr = 'unknown@draftbbs'
            local = addr.split('@')[0] if '@' in addr else addr
            domain = addr.split('@')[1] if '@' in addr else 'draftbbs'
            return f'(({q(name)} NIL {q(local)} {q(domain)}))'

        from_l = addr_list(msg.get('From', ''))
        to_l = addr_list(msg.get('To', ''))
        return (f'({date} {subject} {from_l} {from_l} {from_l} '
                f'{to_l} NIL NIL {irt} {mid})')

    def _make_bodystructure(self, msg):
        ct = msg.get_content_type() or 'text/plain'
        maintype, subtype = ct.split('/', 1) if '/' in ct else (ct, 'plain')
        charset = msg.get_content_charset() or 'utf-8'
        payload = msg.get_payload(decode=True) or b''
        size = len(payload)
        lines = len(payload.split(b'\n'))
        return (f'("{maintype}" "{subtype}" ("charset" "{charset}") '
                f'NIL NIL "8bit" {size} {lines})')

    async def _do_search(self, tag, criteria, is_uid=False):
        msgs = self._selected_messages
        results = [e['uid'] if is_uid else e['seq'] for e in msgs]
        if results:
            await self.send(f'* SEARCH {" ".join(str(r) for r in results)}')
        else:
            await self.send('* SEARCH')
        await self.send_tagged(tag, 'OK', 'SEARCH completed')

    def _parse_sequence_set(self, seq_str: str, is_uid=False) -> list[int]:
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

    async def cmd_SEARCH(self, tag, args, line, full_data):
        if self.state != 'SELECTED':
            await self.send_tagged(tag, 'NO', 'No mailbox selected')
            return
        self._selected_messages = self.store.read_messages(self.selected_folder)
        self._known_count = len(self._selected_messages)
        await self._do_search(tag, args, is_uid=False)

    async def cmd_APPEND(self, tag, args, line, full_data):
        if self.state == 'NOT_AUTHENTICATED':
            await self.send_tagged(tag, 'NO', 'Not authenticated')
            return
        m = re.match(r'"?([^"]*)"?\s*', args)
        if not m:
            await self.send_tagged(tag, 'BAD', 'Invalid APPEND arguments')
            return
        target_folder_raw = m.group(1)
        first_line_bytes = (line + '\r\n').encode('utf-8')
        remaining = full_data[len(first_line_bytes):]
        msg_data = remaining.rstrip(b'\r\n')
        if not msg_data:
            await self.send_tagged(tag, 'BAD', 'Empty message')
            return
        await self._process_incoming(tag, target_folder_raw, msg_data)

    async def cmd_IDLE(self, tag, args, line, full_data):
        await self.send('+ idling')
        self._idle_event = asyncio.Event()
        try:
            while True:
                read_task = asyncio.create_task(self.raw_reader.readline())
                idle_task = asyncio.create_task(self._idle_event.wait())
                done, pending = await asyncio.wait(
                    {read_task, idle_task},
                    return_when=asyncio.FIRST_COMPLETED,
                )
                for task in pending:
                    task.cancel()
                    try:
                        await task
                    except (asyncio.CancelledError, Exception):
                        pass
                if read_task in done:
                    data = read_task.result()
                    if not data or data.strip().upper() == b'DONE':
                        break
                if idle_task in done:
                    self._idle_event.clear()
                    if self.selected_folder:
                        await self._sync_folder()
        finally:
            self._idle_event = None
        if self.selected_folder:
            await self._sync_folder()
        await self.send_tagged(tag, 'OK', 'IDLE terminated')

    async def cmd_STORE(self, tag, args, line, full_data):
        await self.send_tagged(tag, 'NO', 'Flag changes not permitted')

    async def cmd_EXPUNGE(self, tag, args, line, full_data):
        await self.send_tagged(tag, 'NO', 'Use /delete command')

    async def cmd_COPY(self, tag, args, line, full_data):
        await self.send_tagged(tag, 'NO', 'COPY not permitted')

    async def cmd_MOVE(self, tag, args, line, full_data):
        await self.send_tagged(tag, 'NO', 'MOVE not permitted')

    async def cmd_CREATE(self, tag, args, line, full_data):
        folder_encoded = args.strip().strip('"')
        folder = self._decode_folder(folder_encoded)
        self.store.ensure_board(folder)
        await self.send_tagged(tag, 'OK', 'Board created')

    async def cmd_DELETE(self, tag, args, line, full_data):
        await self.send_tagged(tag, 'NO', 'Folder deletion not permitted')

    async def cmd_RENAME(self, tag, args, line, full_data):
        await self.send_tagged(tag, 'NO', 'Folder rename not permitted')

    # ─── Message Processing ──────────────────────────────────────────────

    async def _process_incoming(self, tag, target_folder_raw, msg_data: bytes):
        try:
            msg = email.message_from_bytes(msg_data, policy=email.policy.compat32)
        except Exception as e:
            await self.send_tagged(tag, 'BAD', f'Invalid message: {e}')
            return

        from_raw = msg.get('From', 'anonymous')
        username, password = parse_from_identity(from_raw)
        display_from = make_display_from(username, password)

        subject = decode_header_value(msg.get('Subject', ''))
        board = detect_board(subject)

        if not board:
            await self.send_tagged(tag, 'NO',
                                   'No board tag found. Use [board] in Subject.')
            return

        self.store.ensure_board(board)
        body = get_text_body(msg)

        if is_delete_command(body):
            await self._handle_delete(tag, msg, username, password,
                                      display_from, board)
            return

        headers = {
            'From': display_from,
            'Subject': msg.get('Subject', ''),
            'Date': msg.get('Date') or email.utils.formatdate(localtime=True),
            'Message-ID': generate_message_id(),
        }

        if msg.get('In-Reply-To'):
            headers['In-Reply-To'] = msg['In-Reply-To']
        if msg.get('References'):
            headers['References'] = msg['References']

        new_msg = build_plain_message(headers, body)

        self.store.append_message(board, new_msg)
        log.info(f"POST by {display_from} to [{board}]: {subject}")
        await self.store.events.notify_change(board, source_session=self)
        await self.send_tagged(tag, 'OK', f'[APPENDUID 1 1] Posted to [{board}]')

    async def _handle_delete(self, tag, msg, username, password,
                             display_from, board):
        if not password:
            await self.send_tagged(tag, 'NO',
                                   'Delete requires identity: From = username#password')
            return

        target_msgid = (msg.get('In-Reply-To') or '').strip()
        if not target_msgid:
            refs = (msg.get('References') or '').strip()
            if refs:
                target_msgid = refs.split()[-1].strip()

        if not target_msgid:
            await self.send_tagged(tag, 'NO',
                                   'Reply to the post you want to delete.')
            return

        result = self.store.find_message_by_id(target_msgid)
        if not result:
            await self.send_tagged(tag, 'NO', f'Message {target_msgid} not found')
            return

        target_board, target_msg = result
        target_from = target_msg.get('From', '')
        target_identity = extract_display_identity(target_from)
        my_identity = display_from

        if target_identity != my_identity:
            log.warning(f"DELETE auth failed: {my_identity} vs {target_identity}")

            fail_headers = {
                'From': 'SYSTEM!draftbbs',
                'Subject': f'[{target_board}] Auth failed: delete attempt',
                'Date': email.utils.formatdate(localtime=True),
                'Message-ID': generate_message_id(),
                'In-Reply-To': target_msgid,
            }
            fail_body = (
                f"Authentication failed for delete request.\n"
                f"Attempted by: {my_identity}\n"
                f"Target post by: {target_identity}\n"
                f"Target Message-ID: {target_msgid}\n"
            )
            fail_msg = build_plain_message(fail_headers, fail_body)
            self.store.append_message(target_board, fail_msg)
            await self.store.events.notify_change(target_board, source_session=self)
            await self.send_tagged(tag, 'NO', 'Auth failed. Attempt logged.')
            return

        deleted = self.store.delete_by_message_id(target_board, target_msgid)
        if deleted:
            log.info(f"DELETE by {my_identity}: {target_msgid} from [{target_board}]")
            await self.store.events.notify_change(target_board, source_session=self)
            if self.selected_folder == target_board:
                await self._sync_folder()
            await self.send_tagged(tag, 'OK', f'Deleted from [{target_board}]')
        else:
            await self.send_tagged(tag, 'NO', 'Message not found')


# ─── Server ─────────────────────────────────────────────────────────────────

class DraftBBSServer:
    def __init__(self, data_dir: str, host: str, port: int, boards: list[str]):
        self.store = MboxStore(data_dir, boards)
        self.host = host
        self.port = port
        self._init_welcome()

    def _init_welcome(self):
        msgs = self.store.read_messages('公告')
        if msgs:
            return

        headers = {
            'From': 'SysOp!SYSTEM',
            'Subject': '=?utf-8?B?W+WFrOWRil0gV2VsY29tZSB0byBEcmFmdCBCQlM=?=',
            'Date': email.utils.formatdate(localtime=True),
            'Message-ID': '<welcome@draftbbs>',
        }
        body = (
            "==========================================\n"
            "       Welcome to Draft BBS\n"
            "      Save a Draft to Post!\n"
            "==========================================\n"
            "\n"
            "How to post:\n"
            "  1. Compose a new message\n"
            "  2. From:  nickname#password  (e.g. scateu#passw0rd)\n"
            "  3. Subject: [board] title  (e.g. [water] nice weather)\n"
            "  4. Save as Draft -> published!\n"
            "\n"
            "Reply:  Reply to a post -> Save Draft\n"
            "Delete: Reply -> body = /delete -> Save Draft\n"
            "        (From must match original post)\n"
            "\n"
            "Identity is auto-generated:\n"
            "  scateu#passw0rd  ->  scateu!C200SBxq\n"
            "\n"
            "Boards: [公告] [水区] [技术] [随机]\n"
        )
        welcome = build_plain_message(headers, body)
        self.store.append_message('公告', welcome)
        log.info("Created welcome message")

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
Connect with any IMAP email client:
  Host: localhost  Port: 1143
  Username: anything  Password: anything
  Save a draft to post!
        """
    )
    parser.add_argument('-p', '--port', type=int, default=DEFAULT_PORT)
    parser.add_argument('-H', '--host', default='0.0.0.0')
    parser.add_argument('-d', '--data-dir', default='./bbs_data')
    parser.add_argument('-b', '--boards', nargs='+', default=DEFAULT_BOARDS)
    parser.add_argument('-v', '--verbose', action='store_true')
    parser.add_argument('--salt', default=None)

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
