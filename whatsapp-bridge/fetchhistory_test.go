package main

import (
	"database/sql"
	"testing"

	"go.mau.fi/whatsmeow/types"
)

func TestHistoryAnchor(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE messages (id TEXT, chat_jid TEXT, timestamp TIMESTAMP, is_from_me BOOLEAN);
		INSERT INTO messages VALUES ('old', '1@g.us', '2026-12-25 23:43:47+00:00', 1),
			('new', '1@g.us', '2026-12-25 23:56:51+00:00', 0), ('other', '2@g.us', '2026-12-26 01:00:00+00:00', 0)`); err != nil {
		t.Fatal(err)
	}
	rs := &ReadState{db: db}
	chat := types.NewJID("1", types.GroupServer)
	if a := rs.historyAnchor(chat, false); a.ID != "old" || !a.IsFromMe {
		t.Errorf("oldest anchor = %+v", a)
	}
	if a := rs.historyAnchor(chat, true); a.ID != "new" || a.IsFromMe || a.Timestamp.Unix() != 1798243011 {
		t.Errorf("newest anchor = %+v (%d)", a, a.Timestamp.Unix())
	}
	if a := rs.historyAnchor(types.NewJID("3", types.GroupServer), true); a.ID != "" || a.Timestamp.IsZero() {
		t.Errorf("empty chat anchor = %+v", a)
	}
}
