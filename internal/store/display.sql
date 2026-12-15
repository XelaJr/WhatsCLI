-- Keep thumbnails off the text, search and IPC read paths. Message sequence
-- numbers survive JID reconciliation. Deletion, locks and expiry cascade.
CREATE TABLE wc_media (
    seq INTEGER PRIMARY KEY REFERENCES wc_messages(seq) ON DELETE CASCADE,
    thumbnail BLOB,
    download BLOB
);
CREATE TRIGGER wc_media_remove AFTER UPDATE OF kind ON wc_messages
WHEN OLD.kind IN ('image','sticker') AND NEW.kind<>OLD.kind BEGIN
    DELETE FROM wc_media WHERE seq=OLD.seq;
END;

CREATE TABLE wc_display (
    id INTEGER PRIMARY KEY CHECK(id=1),
    show_media INTEGER NOT NULL,
    keep_visible INTEGER NOT NULL
);
PRAGMA user_version = 3;
