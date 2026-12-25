package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"text/tabwriter"
	"time"

	"github.com/tasanakorn/stele/apps/steop/internal/client"
	"github.com/tasanakorn/stele/apps/steop/internal/datadir"
	"github.com/tasanakorn/stele/apps/steop/internal/store"
)

// contextKey is the session storage key that holds the latest context window
// reading. It lives in the existing KV table, so no schema change is needed
// and an older binary can still open the database.
const contextKey = "context:latest"

// ContextReading is the stored value. The time of the reading is the row's
// updated_at.
type ContextReading struct {
	UsedTokens     int64   `json:"used_tokens"`
	WindowSize     int64   `json:"window_size"`
	UsedPercentage float64 `json:"used_percentage"`
	Model          string  `json:"model,omitempty"`
	SessionName    string  `json:"session_name,omitempty"`
}

// contextReading extracts a reading from the statusline payload. ok is false
// when Claude Code has no numbers yet (before the first answer, or right after
// a compaction).
func contextReading(sess *Session) (r ContextReading, ok bool) {
	cw := sess.ContextWindow
	if cw == nil || cw.ContextWindowSize == nil || *cw.ContextWindowSize <= 0 {
		return r, false
	}
	r.WindowSize = *cw.ContextWindowSize
	r.SessionName = sess.SessionName
	if sess.Model != nil {
		r.Model = sess.Model.ID
	}
	switch u := cw.CurrentUsage; {
	case u != nil:
		r.UsedTokens = u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
	case cw.UsedPercentage != nil:
		r.UsedTokens = int64(math.Round(*cw.UsedPercentage / 100 * float64(r.WindowSize)))
	}
	if r.UsedTokens <= 0 {
		return r, false
	}
	r.UsedPercentage = math.Round(1000*float64(r.UsedTokens)/float64(r.WindowSize)) / 10
	return r, true
}

// saveContext stores the latest context window reading of the session. Like
// telemetry it is best-effort: it runs after rendering, never creates the
// database and swallows every error. With no numbers it removes the old
// reading, so a compacted session does not keep its old size.
func saveContext(c *client.Client, sess *Session) {
	if c == nil || sess == nil || sess.SessionID == "" {
		return
	}
	path, err := datadir.DBPath()
	if err != nil {
		return
	}
	db, err := store.OpenIfExists(path)
	if err != nil || db == nil {
		return
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	id, err := resolveStatuslineSession(ctx, db, c, "", sess)
	if err != nil {
		return
	}
	old, err := db.StorageGet(ctx, id, contextKey)
	if err != nil {
		return
	}
	r, ok := contextReading(sess)
	if !ok {
		if old != nil {
			_, _ = db.StorageDelete(ctx, id, contextKey)
		}
		return
	}
	b, err := json.Marshal(r)
	if err != nil || (old != nil && old.Content == string(b)) {
		return // unchanged: no write
	}
	_, _ = db.StoragePut(ctx, id, contextKey, string(b))
}

type contextRow struct {
	Host       string `json:"host"`
	ProjectDir string `json:"project_dir"`
	SessionID  string `json:"session_id"`
	State      string `json:"state"`
	UpdatedAt  int64  `json:"updated_at"`
	ContextReading
}

func contextRows(ctx context.Context, db *store.DB, all bool) ([]contextRow, error) {
	found, err := db.StorageAcrossSessions(ctx, contextKey)
	if err != nil {
		return nil, err
	}
	rows := []contextRow{}
	for _, f := range found {
		if !all && f.State != "active" {
			continue
		}
		row := contextRow{Host: f.Host, ProjectDir: f.ProjectDir, SessionID: f.SessionID, State: f.State, UpdatedAt: f.UpdatedAt}
		if json.Unmarshal([]byte(f.Content), &row.ContextReading) == nil {
			rows = append(rows, row)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].UsedTokens > rows[j].UsedTokens })
	return rows, nil
}

// runContext implements `steop context [--json] [--all]`: the latest context
// window size of each session, largest first.
func runContext(args []string) {
	var asJSON, all bool
	for _, a := range args {
		switch a {
		case "--json":
			asJSON = true
		case "--all":
			all = true
		default:
			fmt.Fprintln(os.Stderr, "usage: steop context [--json] [--all]")
			fmt.Fprintln(os.Stderr, "  Latest context window size of each active session, largest first.")
			fmt.Fprintln(os.Stderr, "  Saved by `steop statusline`. --all adds stopped sessions.")
			if a == "-h" || a == "--help" {
				return
			}
			os.Exit(2)
		}
	}
	db, err := openStoreDB()
	if err != nil {
		fmt.Fprintf(os.Stderr, "context: open db: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()
	rows, err := contextRows(context.Background(), db, all)
	if err != nil {
		fmt.Fprintf(os.Stderr, "context: %v\n", err)
		os.Exit(1)
	}
	if asJSON {
		writeJSON(rows)
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "TOKENS\tUSED\tWINDOW\tAGE\tSESSION\tFOLDER")
	for _, r := range rows {
		name := r.SessionName
		if name == "" {
			name = r.SessionID
		}
		fmt.Fprintf(w, "%d\t%.1f%%\t%d\t%s\t%s\t%s\n", r.UsedTokens, r.UsedPercentage, r.WindowSize,
			time.Since(time.Unix(r.UpdatedAt, 0)).Round(time.Second), name, r.ProjectDir)
	}
	w.Flush()
}
