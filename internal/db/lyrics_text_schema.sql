-- Word index over lyrics text, for finding a song by a line of it. It is
-- contentless: the text itself stays in the lyrics table only.
CREATE VIRTUAL TABLE IF NOT EXISTS lyrics_text_fts USING fts5(
    text, content='', columnsize=0, tokenize='unicode61 remove_diacritics 2'
);

-- Rows that existed before the index are added in the background. Those with an
-- id in (position, target] are still waiting; every other row is indexed.
CREATE TABLE IF NOT EXISTS lyrics_text_backfill (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    position INTEGER NOT NULL,
    target INTEGER NOT NULL
);
INSERT OR IGNORE INTO lyrics_text_backfill (id, position, target)
SELECT 1, 0, COALESCE(MAX(id), 0) FROM lyrics;

-- Lyrics rows are only ever added, so inserts are all there is to follow.
CREATE TRIGGER IF NOT EXISTS lyrics_text_ai AFTER INSERT ON lyrics
WHEN COALESCE(new.plain_lyrics, new.synced_lyrics, '') <> ''
 AND NOT EXISTS (SELECT 1 FROM lyrics_text_backfill WHERE new.id > position AND new.id <= target)
BEGIN
    INSERT INTO lyrics_text_fts(rowid, text)
    VALUES (new.id, COALESCE(NULLIF(new.plain_lyrics, ''), new.synced_lyrics));
END;
