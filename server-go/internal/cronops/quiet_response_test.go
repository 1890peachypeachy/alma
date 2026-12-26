package cronops

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/yetone/alma/server-go/internal/jsonx"

	_ "github.com/ncruces/go-sqlite3/driver"
)

// The "response" op decides whether a finished run is posted: a silence
// marker as its last words is quiet, whatever it said between its tools.
func TestResponseQuietForSilenceMarkers(t *testing.T) {
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE chat_messages (id TEXT, thread_id TEXT, message TEXT)`); err != nil {
		t.Fatal(err)
	}
	o := &Ops{DB: func() *sql.DB { return db }}
	for text, quiet := range map[string]bool{
		"[SILENT]": true, "**[SILENT]**": true, "NO_REPLY": true, "(no output)": true,
		"Three jobs answered [SILENT]": false, "Backup failed.": false,
	} {
		msg := `{"role":"assistant","parts":[{"type":"text","text":"Checking the log."},{"type":"tool-Bash","toolCallId":"t1","state":"output-available"},{"type":"text","text":` + jsonx.MarshalString(text) + `}]}`
		if _, err := db.Exec(`DELETE FROM chat_messages`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO chat_messages VALUES ('m1', 't1', ?)`, msg); err != nil {
			t.Fatal(err)
		}
		b := jsonx.NewObject()
		b.Set("messageId", "m1")
		r, err := o.response(context.Background(), b)
		if err != nil {
			t.Fatal(err)
		}
		if r.Val("finalText") != text || r.Val("quietFinal") != quiet {
			t.Errorf("%q: finalText %v, quietFinal %v, want %v", text, r.Val("finalText"), r.Val("quietFinal"), quiet)
		}
	}
}
