"""Read-only queries against the bridge's local message index."""

import json
import os
import re
import sqlite3
import threading
from datetime import UTC, datetime
from pathlib import Path
from typing import Any, Literal

STORE = Path(os.getenv("WHATSAPP_STORE_DIR", Path(__file__).resolve().parents[1] / "bridge" / "store")).resolve()
MESSAGES_DB_PATH = STORE / "messages.db"
_local = threading.local()
Row = dict[str, Any]


def database() -> sqlite3.Connection:
    if getattr(_local, "path", None) != MESSAGES_DB_PATH:
        if not MESSAGES_DB_PATH.is_file():
            raise RuntimeError("No message database. Start the bridge and check WHATSAPP_STORE_DIR.")
        db = sqlite3.connect(MESSAGES_DB_PATH.as_uri() + "?mode=ro", uri=True, timeout=10)
        if db.execute("PRAGMA user_version").fetchone()[0] != 1:
            db.close()
            raise RuntimeError("Incompatible messages.db. Run the matching bridge to migrate it first.")
        db.row_factory = sqlite3.Row
        db.create_function("fold", 1, lambda value: (value or "").casefold(), deterministic=True)
        _local.db, _local.path = db, MESSAGES_DB_PATH
    return _local.db


def normalize(raw: str) -> str:
    raw = raw.strip()
    if "@" not in raw:
        raw = re.sub(r"[ ()-]", "", raw.removeprefix("+")) + "@s.whatsapp.net"
    if not re.fullmatch(r"(?:[0-9]{5,15}@s\.whatsapp\.net|[0-9]+@lid|[0-9]+(?:-[0-9]+)?@g\.us|[0-9]+@newsletter|status@broadcast)", raw):
        raise ValueError("Expected an international phone number or WhatsApp JID")
    return raw


def canonical(raw: str) -> str:
    jid = normalize(raw)
    if jid.endswith("@lid"):
        row = database().execute("SELECT pn FROM aliases WHERE lid=?", (jid,)).fetchone()
        if row:
            return row[0]
    return jid


def _scope(column: str, where: list[str], params: list) -> None:
    allowed = os.getenv("WHATSAPP_ALLOWED_CHATS")
    if allowed:
        ids = [canonical(j) for j in allowed.split(",")]
        where.append(f"{column} IN (SELECT value FROM json_each(?))")
        params.append(json.dumps(ids))


def _page(limit: int, page: int) -> tuple[int, int]:
    if not 1 <= limit <= 100 or not 0 <= page <= 1_000_000:
        raise ValueError("limit must be 1..100 and page must be 0..1000000")
    return limit, limit * page


def _date(value: str) -> str:
    dt = datetime.fromisoformat(value)
    if dt.tzinfo is None:
        dt = dt.replace(tzinfo=UTC)
    return dt.astimezone(UTC).isoformat(timespec="milliseconds").replace("+00:00", "Z")


def _where(clauses: list[str]) -> str:
    return " WHERE " + " AND ".join(clauses) if clauses else ""


def _rows(sql: str, params: list) -> list[Row]:
    result = []
    for row in database().execute(sql, params):
        item = dict(row)
        for key in ("is_from_me", "is_read", "edited", "voice", "last_is_from_me"):
            if item.get(key) is not None:
                item[key] = bool(item[key])
        if "poll_options" in item:
            if item["poll_options"]:
                item["poll_options"] = json.loads(item["poll_options"])
            else:
                del item["poll_options"], item["max_selections"]
        result.append(item)
    return result


def search_contacts(query: str, limit: int = 50, page: int = 0) -> list[Row]:
    """Find saved contacts and direct correspondents by name or phone. Pages start at 0."""
    where = ["(jid LIKE '%@s.whatsapp.net' OR jid LIKE '%@lid')",
             "(instr(fold(name),?) OR instr(jid,?))"]
    params = [query.casefold(), re.sub(r"[+ ()-]", "", query) if re.search(r"[0-9]", query) else query]
    _scope("jid", where, params)
    return _rows("""
        WITH people AS (
          SELECT jid,name FROM contacts UNION ALL
          SELECT jid,name FROM chats WHERE NOT EXISTS (SELECT 1 FROM contacts WHERE contacts.jid=chats.jid)
        )
        SELECT jid,name,CASE WHEN jid LIKE '%@s.whatsapp.net' THEN substr(jid,1,instr(jid,'@')-1) END AS phone_number
        FROM people""" + _where(where) + " ORDER BY fold(name),jid LIMIT ? OFFSET ?",
        [*params, *_page(limit, page)])


_CHAT_NAME = "coalesce(person.name,nullif(c.name,''),c.jid)"
_SENDER_NAME = """CASE WHEN m.is_from_me THEN 'Me' ELSE
    coalesce(sender.name,nullif(direct.name,''),m.sender) END"""
_SENDER_JOINS = """
    LEFT JOIN contacts sender ON sender.jid=m.sender
    LEFT JOIN chats direct ON direct.jid=m.sender"""
_UNREAD = "is_from_me=0 AND is_read=0"


def _chats(*, query: str = "", limit: int = 20, page: int = 0, include_last: bool = True,
           sort_by: str = "last_active", exact: str = "", contact: str = "",
           unread: bool = False, coverage: bool = False) -> list[Row]:
    where, params = [], []
    _scope("c.jid", where, params)
    if query:
        where.append(f"(instr(fold({_CHAT_NAME}),?) OR instr(c.jid,?))")
        params.extend([query.casefold(), query.removeprefix("+")])
    if exact:
        where.append("c.jid=?")
        params.append(canonical(exact))
    if contact:
        who = canonical(contact)
        where.append("(c.jid=? OR c.jid IN (SELECT chat_jid FROM messages WHERE sender=?))")
        params.extend([who, who])
    if unread:
        where.append(f"EXISTS (SELECT 1 FROM messages WHERE chat_jid=c.jid AND {_UNREAD})")
    fields = f"""c.jid, {_CHAT_NAME} AS name, c.last_message_time,
        (SELECT count(*) FROM messages WHERE chat_jid=c.jid AND {_UNREAD}) AS unread_count"""
    joins = " FROM chats c LEFT JOIN contacts person ON person.jid=c.jid"
    if coverage:
        fields += """, (SELECT count(*) FROM messages WHERE chat_jid=c.jid) AS message_count,
            (SELECT min(timestamp) FROM messages WHERE chat_jid=c.jid) AS oldest,
            (SELECT max(timestamp) FROM messages WHERE chat_jid=c.jid) AS newest"""
    if include_last:
        fields += f""", m.id AS last_message_id, m.content AS last_message, m.kind AS last_message_type,
            m.sender AS last_sender, {_SENDER_NAME} AS last_sender_name, m.is_from_me AS last_is_from_me"""
        joins += """ LEFT JOIN messages m ON m.rowid=(
            SELECT rowid FROM messages WHERE chat_jid=c.jid ORDER BY timestamp DESC,id DESC LIMIT 1)
            """ + _SENDER_JOINS
    else:
        fields += """, NULL AS last_message_id, NULL AS last_message, NULL AS last_message_type,
            NULL AS last_sender, NULL AS last_sender_name, NULL AS last_is_from_me"""
    order = {"name": f"fold({_CHAT_NAME})", "last_active": "c.last_message_time DESC"}[sort_by]
    return _rows(f"SELECT {fields}{joins}{_where(where)} ORDER BY {order},c.jid LIMIT ? OFFSET ?",
                 [*params, *_page(limit, page)])


def list_chats(query: str = "", limit: int = 20, page: int = 0, include_last_message: bool = True,
               sort_by: Literal["last_active", "name"] = "last_active", unread_only: bool = False) -> list[Row]:
    """List chats by name or JID with unread counts. Pages start at 0; limit 1..100."""
    return _chats(query=query, limit=limit, page=page, include_last=include_last_message,
                  sort_by=sort_by, unread=unread_only)


def get_chat(chat_jid: str, include_last_message: bool = True) -> Row | None:
    """Look up one chat by its exact JID."""
    rows = _chats(exact=normalize(chat_jid), include_last=include_last_message, limit=1)
    return rows[0] if rows else None


def get_direct_chat_by_contact(sender_phone_number: str) -> Row | None:
    """Look up an exact phone number including country code or a contact JID."""
    jid = canonical(sender_phone_number)
    if not jid.endswith(("@s.whatsapp.net", "@lid")):
        raise ValueError("A phone number or direct JID is required")
    return get_chat(jid)


def get_contact_chats(jid: str, limit: int = 20, page: int = 0) -> list[Row]:
    """List the direct chat and chats with messages from this contact, once per chat."""
    return _chats(contact=normalize(jid), limit=limit, page=page)


def get_history_coverage(query: str = "", limit: int = 20, page: int = 0) -> list[Row]:
    """Show the count and oldest/newest timestamps available locally per chat."""
    return _chats(query=query, limit=limit, page=page, include_last=False, coverage=True)


_FIELDS = f"""m.id, m.chat_jid, {_CHAT_NAME} AS chat_name, m.timestamp, m.sender,
    {_SENDER_NAME} AS sender_name, m.is_from_me, m.content, m.kind, m.is_read, m.edited,
    m.media_type, m.filename, m.mime_type, m.file_length, m.duration, m.voice,
    m.quoted_id, m.quoted_sender, m.poll_options, m.max_selections"""
_JOINS = """ JOIN chats c ON c.jid=m.chat_jid
    LEFT JOIN contacts person ON person.jid=c.jid""" + _SENDER_JOINS
_MESSAGES = f"SELECT {_FIELDS} FROM messages m{_JOINS}"
_ORDER = " ORDER BY m.timestamp DESC,m.id DESC,m.chat_jid LIMIT ? OFFSET ?"


def _context(hits: list[Row], before: int, after: int) -> None:
    if not 0 <= before <= 50 or not 0 <= after <= 50 or (before + after) * len(hits) > 500:
        raise ValueError("Use 0..50 per side and no more than 500 context messages per page")
    if not hits:
        return
    # Correlated index seeks bound work to each hit's neighborhood, not the full chat.
    anchors = json.dumps([[m["chat_jid"], m["timestamp"], m["id"]] for m in hits])
    for key, count, op, order in (("before", before, "<", "DESC"), ("after", after, ">", "ASC")):
        for hit in hits:
            hit[key] = []
        if not count:
            continue
        rows = _rows(f"""
            SELECT h.key AS anchor, {_FIELDS} FROM json_each(?) h
            CROSS JOIN messages m ON m.rowid IN (
                SELECT rowid FROM messages WHERE chat_jid=json_extract(h.value,'$[0]')
                AND (timestamp,id) {op} (json_extract(h.value,'$[1]'),json_extract(h.value,'$[2]'))
                ORDER BY timestamp {order},id {order} LIMIT ?)
            {_JOINS} ORDER BY h.key,m.timestamp,m.id""", [anchors, count])
        for row in rows:
            hits[row.pop("anchor")][key].append(row)


def list_messages(after: str = "", before: str = "", sender_phone_number: str = "", chat_jid: str = "",
                  query: str = "", limit: int = 20, page: int = 0, include_context: bool = True,
                  context_before: int = 1, context_after: int = 1, unread_only: bool = False,
                  media_type: str = "") -> list[Row]:
    """Newest matches first. ISO-8601 after/before are exclusive (default UTC). Search is literal.
    Use a phone or JID for sender; context is nested separately. Page starts at 0, limit 1..100.
    """
    where, params = [], []
    _scope("m.chat_jid", where, params)
    for value, op in ((after, ">"), (before, "<")):
        if value:
            where.append(f"m.timestamp {op} ?")
            params.append(_date(value))
    if sender_phone_number:
        where.append("m.sender=?")
        params.append(canonical(sender_phone_number))
    if chat_jid:
        where.append("m.chat_jid=?")
        params.append(canonical(chat_jid))
    if media_type:
        where.append("m.media_type=?")
        params.append(media_type)
    if unread_only:
        where.append("m.is_from_me=0 AND m.is_read=0")
    if query:
        if "\0" in query:
            raise ValueError("NUL is not supported in search terms")
        if len(query) >= 3 and database().execute("SELECT sqlite_compileoption_used('ENABLE_FTS5')").fetchone()[0]:
            where.append("m.rowid IN (SELECT rowid FROM messages_fts WHERE messages_fts MATCH ?)")
            params.append('"' + query.replace('"', '""') + '"')
        else:
            where.append("instr(fold(m.content),?)")
            params.append(query.casefold())
    hits = _rows(_MESSAGES + _where(where) + _ORDER, [*params, *_page(limit, page)])
    if include_context:
        _context(hits, context_before, context_after)
    return hits


def get_message_context(message_id: str, before: int = 5, after: int = 5, chat_jid: str = "") -> Row:
    """Get a message and its chronological neighbors. Supply chat_jid if the ID is ambiguous."""
    where, params = ["m.id=?"], [message_id]
    _scope("m.chat_jid", where, params)
    if chat_jid:
        where.append("m.chat_jid=?")
        params.append(canonical(chat_jid))
    hits = _rows(_MESSAGES + _where(where) + " LIMIT 2", params)
    if not hits:
        raise ValueError("Message not found")
    if len(hits) > 1:
        raise ValueError("Ambiguous message_id; specify chat_jid")
    _context(hits, before, after)
    msg = hits[0]
    return {"before": msg.pop("before"), "after": msg.pop("after"), "message": msg}


def get_last_interaction(jid: str) -> Row | None:
    """Get the newest direct message in either direction or group message from this contact."""
    who = canonical(jid)
    where, params = ["(m.chat_jid=? OR m.sender=?)"], [who, who]
    _scope("m.chat_jid", where, params)
    rows = _rows(_MESSAGES + _where(where) + _ORDER, [*params, 1, 0])
    return rows[0] if rows else None


if __name__ == "__main__":
    import argparse
    import sys

    parser = argparse.ArgumentParser(description="Export one local chat to stdout as JSON Lines, without media keys.")
    parser.add_argument("chat_jid")
    args = parser.parse_args()
    chat = get_chat(args.chat_jid, include_last_message=False)
    if not chat:
        parser.error("Chat unavailable")
    for row in database().execute(_MESSAGES + " WHERE m.chat_jid=? ORDER BY m.timestamp,m.id", (chat["jid"],)):
        sys.stdout.buffer.write((json.dumps(dict(row), ensure_ascii=False) + "\n").encode("utf-8"))
