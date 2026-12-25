package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tasanakorn/stele/apps/steop/internal/client"
	"github.com/tasanakorn/stele/apps/steop/internal/store"
)

func payload(t *testing.T, id, window string) *Session {
	t.Helper()
	s, ok := parseSession(strings.NewReader(fmt.Sprintf(
		`{"session_id":%q,"session_name":"n-%s","model":{"id":"m"},"workspace":{"project_dir":"/p"},"context_window":%s}`, id, id, window)))
	if !ok {
		t.Fatal("bad payload")
	}
	return s
}

func TestContextIsSavedPerSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "steop.db")
	t.Setenv("STEOP_DB", path)
	c := client.New("http://127.0.0.1:0", "").WithRequestContext("h", "/p")

	saveContext(c, payload(t, "a", `{"context_window_size":1000000,"used_percentage":21}`))
	if fileExists(path) {
		t.Fatal("the statusline must not create the database")
	}

	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	for _, id := range []string{"a", "b"} {
		if _, err := db.SessionStart(ctx, store.Identity{Host: "h", ProjectDir: "/p", SessionID: id}, nil); err != nil {
			t.Fatal(err)
		}
	}

	saveContext(c, payload(t, "a", `{"context_window_size":1000000,"used_percentage":21}`))
	saveContext(c, payload(t, "b", `{"context_window_size":200000,"used_percentage":90,"current_usage":{"input_tokens":5,"cache_creation_input_tokens":1000,"cache_read_input_tokens":179000}}`))
	rows, err := contextRows(ctx, db, false)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	got := map[string]contextRow{rows[0].SessionID: rows[0], rows[1].SessionID: rows[1]}
	if got["a"].UsedTokens != 210000 || got["b"].UsedTokens != 180005 || got["b"].UsedPercentage != 90 || got["b"].SessionName != "n-b" {
		t.Errorf("got %+v", got)
	}

	// Right after a compaction there are no numbers: the old size must go.
	saveContext(c, payload(t, "b", `{"context_window_size":200000,"used_percentage":null,"current_usage":null}`))
	if _, err := db.SessionStop(ctx, store.Identity{Host: "h", ProjectDir: "/p", SessionID: "a"}); err != nil {
		t.Fatal(err)
	}
	if rows, _ = contextRows(ctx, db, false); len(rows) != 0 {
		t.Errorf("active rows = %+v, want none", rows)
	}
	if rows, _ = contextRows(ctx, db, true); len(rows) != 1 || rows[0].State != "stopped" {
		t.Errorf("all rows = %+v, want the stopped one", rows)
	}
}

func TestContextWithoutNumbers(t *testing.T) {
	for _, w := range []string{`null`, `{}`, `{"context_window_size":0,"used_percentage":5}`, `{"context_window_size":200000}`} {
		if r, ok := contextReading(payload(t, "a", w)); ok {
			t.Errorf("%s gave %+v", w, r)
		}
	}
}
