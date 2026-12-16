-- Versions for whatsmeow are managed separately in whatsmeow_version.
CREATE TABLE wc_chats (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    jid TEXT NOT NULL UNIQUE,
    name TEXT NOT NULL DEFAULT '',
    name_rank INTEGER NOT NULL DEFAULT 0,
    search_name TEXT NOT NULL DEFAULT '',
    is_group INTEGER NOT NULL DEFAULT 0,
    visible INTEGER NOT NULL DEFAULT 0,
    locked INTEGER NOT NULL DEFAULT 0,
    last_ts INTEGER NOT NULL DEFAULT 0,
    read_ts INTEGER NOT NULL DEFAULT -1,
    read_seq INTEGER NOT NULL DEFAULT 0,
    history_ts INTEGER NOT NULL DEFAULT -1,
    clear_ts INTEGER NOT NULL DEFAULT -1,
    unread INTEGER NOT NULL DEFAULT 0,
    timer INTEGER,
    timer_version INTEGER NOT NULL DEFAULT 0,
    preview TEXT NOT NULL DEFAULT '',
    preview_ts INTEGER NOT NULL DEFAULT 0,
    preview_exp INTEGER NOT NULL DEFAULT 0,
    preview_dirty INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX wc_chats_recent ON wc_chats(last_ts,seq) WHERE visible=1 AND locked=0;
CREATE INDEX wc_chats_type ON wc_chats(is_group,last_ts,seq) WHERE visible=1 AND locked=0;
CREATE INDEX wc_chats_unread ON wc_chats(last_ts,seq) WHERE visible=1 AND locked=0 AND unread>0;
CREATE INDEX wc_chats_meta ON wc_chats(jid,name,locked) WHERE locked<>0 OR (name_rank>=3 AND name<>'');

CREATE TABLE wc_aliases (source TEXT PRIMARY KEY, target TEXT NOT NULL) WITHOUT ROWID;
CREATE INDEX wc_alias_target ON wc_aliases(target);

CREATE TABLE wc_messages (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    jid TEXT NOT NULL REFERENCES wc_chats(jid),
    chat_key TEXT AS (CASE WHEN body<>'' THEN hex(jid) ELSE '' END),
    mid TEXT NOT NULL,
    sender_id TEXT NOT NULL,
    sender TEXT NOT NULL,
    mine INTEGER NOT NULL,
    author TEXT AS (CASE WHEN mine=1 THEN 'self' ELSE 'peer:'||sender_id END),
    ts INTEGER NOT NULL,
    kind TEXT NOT NULL,
    body TEXT NOT NULL,
    status INTEGER NOT NULL,
    reply_to TEXT NOT NULL,
    edited_at INTEGER NOT NULL DEFAULT 0,
    expires INTEGER NOT NULL DEFAULT 0,
    has_media INTEGER NOT NULL DEFAULT 0,
    UNIQUE (jid,mid)
);
CREATE INDEX wc_messages_recent ON wc_messages(jid,ts,seq);
CREATE INDEX wc_messages_clock ON wc_messages(ts,seq,expires);
CREATE INDEX wc_messages_sender_nonempty ON wc_messages(sender_id) WHERE sender_id<>'';
CREATE INDEX wc_messages_expiry ON wc_messages(expires) WHERE expires>0;
CREATE INDEX wc_pending_send ON wc_messages(status) WHERE status=1;

-- An older history snapshot may omit an ephemeral timer. Keep only the
-- identifiers needed to prevent the same author's expired payload from
-- returning. This table is cleared on account changes.
CREATE TABLE wc_expired (
    jid TEXT NOT NULL,
    mid TEXT NOT NULL,
    author TEXT NOT NULL,
    PRIMARY KEY (jid,mid,author)
) WITHOUT ROWID;
CREATE INDEX wc_expired_author ON wc_expired(author);
CREATE TRIGGER wc_expiry BEFORE DELETE ON wc_messages WHEN OLD.expires>0 AND OLD.expires<=unixepoch() BEGIN
    INSERT OR IGNORE INTO wc_expired(jid,mid,author) VALUES(OLD.jid,OLD.mid,OLD.author);
END;
CREATE TRIGGER wc_no_replay BEFORE INSERT ON wc_messages
WHEN EXISTS(SELECT 1 FROM wc_expired WHERE jid=NEW.jid AND mid=NEW.mid AND author=NEW.author) BEGIN
    SELECT raise(IGNORE);
END;

-- An external-content index avoids retaining a second copy of every body.
-- Delete from FTS before deleting or changing the corresponding original row.
CREATE VIRTUAL TABLE wc_search USING fts4(
    body, chat_key, content='wc_messages', tokenize=unicode61 "remove_diacritics=2"
);
INSERT INTO wc_search(wc_search) VALUES('automerge=8');
CREATE TRIGGER wc_index_insert AFTER INSERT ON wc_messages WHEN NEW.body<>'' BEGIN
    INSERT INTO wc_search(docid,body,chat_key) VALUES(NEW.seq,NEW.body,NEW.chat_key);
END;
CREATE TRIGGER wc_index_delete BEFORE DELETE ON wc_messages WHEN OLD.body<>'' BEGIN
    DELETE FROM wc_search WHERE docid=OLD.seq;
END;
CREATE TRIGGER wc_index_edit_before BEFORE UPDATE OF body,jid ON wc_messages
WHEN OLD.body<>'' AND (NEW.body<>OLD.body OR NEW.jid<>OLD.jid) BEGIN
    DELETE FROM wc_search WHERE docid=OLD.seq;
END;
CREATE TRIGGER wc_index_edit_after AFTER UPDATE OF body,jid ON wc_messages
WHEN NEW.body<>'' AND (NEW.body<>OLD.body OR NEW.jid<>OLD.jid) BEGIN
    INSERT INTO wc_search(docid,body,chat_key) VALUES(NEW.seq,NEW.body,NEW.chat_key);
END;
CREATE TRIGGER wc_forget_unread AFTER DELETE ON wc_messages WHEN OLD.mine=0 AND OLD.kind<>'deleted' BEGIN
    UPDATE wc_chats SET unread=unread-1 WHERE jid=OLD.jid AND unread>0
        AND (read_ts<OLD.ts OR (read_ts=OLD.ts AND read_seq<OLD.seq));
END;
CREATE TRIGGER wc_revoke_unread AFTER UPDATE OF kind ON wc_messages
WHEN OLD.mine=0 AND OLD.kind<>'deleted' AND NEW.kind='deleted' BEGIN
    UPDATE wc_chats SET unread=unread-1 WHERE jid=OLD.jid AND unread>0
        AND (read_ts<OLD.ts OR (read_ts=OLD.ts AND read_seq<OLD.seq));
END;
CREATE TRIGGER wc_preview_delete AFTER DELETE ON wc_messages BEGIN
    UPDATE wc_chats SET preview_dirty=1 WHERE jid=OLD.jid AND preview_dirty=0 AND preview_ts<=OLD.ts;
END;
CREATE TRIGGER wc_preview_update AFTER UPDATE OF body,kind,expires,ts,jid ON wc_messages BEGIN
    UPDATE wc_chats SET preview_dirty=1 WHERE jid=OLD.jid AND preview_dirty=0 AND preview_ts<=OLD.ts;
    UPDATE wc_chats SET preview_dirty=1 WHERE jid=NEW.jid AND OLD.jid<>NEW.jid AND preview_dirty=0 AND preview_ts<=NEW.ts;
END;

-- Out-of-order revocations and edits are invisible until the original arrives
-- and its author can be checked. Deleted payloads are never stored here.
CREATE TABLE wc_overrides (
    jid TEXT NOT NULL,
    mid TEXT NOT NULL,
    author TEXT NOT NULL,
    ts INTEGER NOT NULL,
    kind TEXT NOT NULL,
    body TEXT NOT NULL,
    expires INTEGER NOT NULL,
    gc INTEGER NOT NULL,
    PRIMARY KEY (jid,mid,author)
) WITHOUT ROWID;
CREATE INDEX wc_overrides_expiry ON wc_overrides(gc) WHERE gc>0;
CREATE INDEX wc_overrides_author ON wc_overrides(author);

-- Retain only hashes when the referenced outbound text is purged. Reusing an
-- idempotency key after expiry must still never dispatch a second message.
CREATE TABLE wc_sends (
    key_hash BLOB PRIMARY KEY,
    jid TEXT NOT NULL,
    mid TEXT NOT NULL,
    digest BLOB NOT NULL
) WITHOUT ROWID;
CREATE INDEX wc_sent_chat ON wc_sends(jid);
PRAGMA user_version = 2;
