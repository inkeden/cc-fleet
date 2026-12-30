package hub

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"ccfleet/internal/proto"

	_ "modernc.org/sqlite"
)

// db is the hub's SQLite store (fleet.db): audit log, user activity and the
// recording segment index plus its FTS5 full-text table. config.json still
// holds users and machines; this is append-mostly operational data.
type db struct {
	sql  *sql.DB
	path string
}

// openDB opens (creating if needed) fleet.db in WAL mode and applies the schema.
func openDB(path string) (*db, error) {
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// modernc.org/sqlite is cgo-free but the single writer still benefits from
	// serialising; a small pool avoids "database is locked" under WAL.
	sqlDB.SetMaxOpenConns(1)
	d := &db{sql: sqlDB, path: path}
	if err := d.migrate(); err != nil {
		sqlDB.Close()
		return nil, err
	}
	// Best-effort: keep the DB files owner-only (the data dir is already 0700).
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Chmod(path+suffix, 0o600)
	}
	return d, nil
}

func (d *db) close() error {
	if d == nil {
		return nil
	}
	return d.sql.Close()
}

const schema = `
CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT);

CREATE TABLE IF NOT EXISTS audit (
  id      INTEGER PRIMARY KEY AUTOINCREMENT,
  ts      INTEGER NOT NULL,            -- unix milliseconds
  time    TEXT    NOT NULL,            -- RFC3339Nano, for display
  event   TEXT    NOT NULL,
  "user"  TEXT, owner TEXT, ip TEXT, machine TEXT, method TEXT, "session" TEXT,
  ok      INTEGER,                     -- NULL | 0 | 1
  error   TEXT, detail TEXT
);
CREATE INDEX IF NOT EXISTS idx_audit_ts ON audit(ts);

CREATE TABLE IF NOT EXISTS activity (
  id     INTEGER PRIMARY KEY AUTOINCREMENT,
  ts     INTEGER NOT NULL,
  time   TEXT NOT NULL,
  "user" TEXT NOT NULL,
  ip     TEXT,
  route  TEXT NOT NULL,
  target TEXT
);
CREATE INDEX IF NOT EXISTS idx_activity_ts ON activity(ts);

CREATE TABLE IF NOT EXISTS recordings (
  id      INTEGER PRIMARY KEY AUTOINCREMENT,
  owner   TEXT NOT NULL,
  machine TEXT NOT NULL,
  "session" TEXT NOT NULL,
  name    TEXT,
  start   INTEGER NOT NULL,            -- unix seconds
  "end"   INTEGER NOT NULL DEFAULT 0,  -- unix seconds, 0 = still being written
  bytes   INTEGER NOT NULL DEFAULT 0,
  cols    INTEGER NOT NULL DEFAULT 0,
  rows    INTEGER NOT NULL DEFAULT 0,
  path    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_rec ON recordings(owner, machine, "session", start);

CREATE VIRTUAL TABLE IF NOT EXISTS rec_fts USING fts5(body, rec_id UNINDEXED, ts UNINDEXED);

CREATE TABLE IF NOT EXISTS events (
  id      INTEGER PRIMARY KEY AUTOINCREMENT,
  ts      INTEGER NOT NULL,            -- unix milliseconds
  time    TEXT    NOT NULL,            -- RFC3339Nano, for display
  owner   TEXT    NOT NULL,
  machine TEXT    NOT NULL,
  "session" TEXT  NOT NULL,
  name    TEXT,                        -- session name at the time
  agent   TEXT,                        -- claude | codex
  type    TEXT    NOT NULL,
  notif   TEXT, status TEXT, title TEXT, message TEXT, tool TEXT, command TEXT,
  evid    TEXT                         -- agent-assigned event id for dedup ("" = legacy)
);
CREATE INDEX IF NOT EXISTS idx_events ON events(owner, machine, "session", ts);

CREATE TABLE IF NOT EXISTS push_subs (
  id       INTEGER PRIMARY KEY AUTOINCREMENT,
  "user"   TEXT NOT NULL,
  endpoint TEXT NOT NULL UNIQUE,
  p256dh   TEXT NOT NULL,
  auth     TEXT NOT NULL,
  created  INTEGER NOT NULL,           -- unix seconds
  login    TEXT NOT NULL DEFAULT ''    -- login that subscribed (loginID); "" = before this was tracked
);
CREATE INDEX IF NOT EXISTS idx_push_user ON push_subs("user");
`

func (d *db) migrate() error {
	if _, err := d.sql.Exec(schema); err != nil {
		return err
	}
	// M6: add the per-event dedup id to pre-existing events tables. ADD COLUMN
	// is not idempotent in SQLite, so guard it on the column being absent.
	has, err := d.hasColumn("events", "evid")
	if err != nil {
		return err
	}
	if !has {
		if _, err := d.sql.Exec(`ALTER TABLE events ADD COLUMN evid TEXT`); err != nil {
			return err
		}
	}
	if has, err = d.hasColumn("push_subs", "login"); err != nil {
		return err
	}
	if !has {
		if _, err := d.sql.Exec(`ALTER TABLE push_subs ADD COLUMN login TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	// Partial unique index: dedup only rows that carry an id. Legacy rows (id
	// "") are excluded, so they never collide and old agents keep working.
	_, err = d.sql.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_events_dedup ON events(owner, machine, evid) WHERE evid <> ''`)
	return err
}

// hasColumn reports whether table has a column of the given name.
func (d *db) hasColumn(table, column string) (bool, error) {
	rows, err := d.sql.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

// ---- meta ----

func (d *db) metaGet(key string) (string, bool, error) {
	var v string
	err := d.sql.QueryRow(`SELECT value FROM meta WHERE key=?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return v, err == nil, err
}

func (d *db) metaSet(key, value string) error {
	_, err := d.sql.Exec(`INSERT INTO meta(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// ---- audit ----

// insertAudit writes one audit row (the DB is the source of truth for reads).
func (d *db) insertAudit(e AuditEvent) error {
	ts := time.Now().UnixMilli()
	if t, err := time.Parse(time.RFC3339Nano, e.Time); err == nil {
		ts = t.UnixMilli()
	}
	var ok any
	if e.OK != nil {
		if *e.OK {
			ok = 1
		} else {
			ok = 0
		}
	}
	_, err := d.sql.Exec(`INSERT INTO audit(ts,time,event,"user",owner,ip,machine,method,"session",ok,error,detail)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		ts, e.Time, e.Event, e.User, e.Owner, e.IP, e.Machine, e.Method, e.Session, ok, e.Error, e.Detail)
	return err
}

// importAuditJSONL imports an existing audit.jsonl into the audit table once
// (guarded by a meta marker), so historical events survive the move to SQLite.
func (d *db) importAuditJSONL(path string) (int, error) {
	if _, done, err := d.metaGet("audit_imported"); err != nil {
		return 0, err
	} else if done {
		return 0, nil
	}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return 0, d.metaSet("audit_imported", "1")
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()
	tx, err := d.sql.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	n := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e AuditEvent
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		ts := int64(0)
		if t, err := time.Parse(time.RFC3339Nano, e.Time); err == nil {
			ts = t.UnixMilli()
		}
		var ok any
		if e.OK != nil {
			if *e.OK {
				ok = 1
			} else {
				ok = 0
			}
		}
		if _, err := tx.Exec(`INSERT INTO audit(ts,time,event,"user",owner,ip,machine,method,"session",ok,error,detail)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
			ts, e.Time, e.Event, e.User, e.Owner, e.IP, e.Machine, e.Method, e.Session, ok, e.Error, e.Detail); err != nil {
			return 0, err
		}
		n++
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`INSERT INTO meta(key,value) VALUES('audit_imported','1')`); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// logFilter holds the common filters of the audit and activity queries.
type logFilter struct {
	user, owner, event, machine, method, q string
	since, until                           int64 // unix seconds, 0 = unbounded
	limit                                  int   // <=500, default 100
	before                                 int64 // id, 0 = none (newest first)
}

func (f *logFilter) norm() {
	if f.limit <= 0 {
		f.limit = 100
	} else if f.limit > 500 {
		f.limit = 500
	}
}

// where builds the shared WHERE clause (used by audit; activity ignores the
// fields it has no column for).
func (f logFilter) where(qCols []string) (string, []any) {
	var cond []string
	var args []any
	add := func(c string, v any) { cond = append(cond, c); args = append(args, v) }
	if f.user != "" {
		add(`"user"=?`, f.user)
	}
	if f.owner != "" {
		add(`owner=?`, f.owner)
	}
	if f.event != "" {
		add(`event=?`, f.event)
	}
	if f.machine != "" {
		add(`machine=?`, f.machine)
	}
	if f.method != "" {
		add(`method=?`, f.method)
	}
	if f.since > 0 {
		add(`ts>=?`, f.since*1000)
	}
	if f.until > 0 {
		add(`ts<=?`, f.until*1000+999)
	}
	if f.before > 0 {
		add(`id<?`, f.before)
	}
	if f.q != "" && len(qCols) > 0 {
		like := "%" + f.q + "%"
		var ors []string
		for _, c := range qCols {
			ors = append(ors, c+" LIKE ?")
			args = append(args, like)
		}
		cond = append(cond, "("+strings.Join(ors, " OR ")+")")
	}
	if len(cond) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(cond, " AND "), args
}

// queryAudit returns audit rows newest first, matching f.
func (d *db) queryAudit(f logFilter) ([]proto.AuditRow, error) {
	f.norm()
	where, args := f.where([]string{"machine", "method", `"session"`, "error", "detail", `"user"`, "owner"})
	q := `SELECT id,time,event,"user",owner,ip,machine,method,"session",ok,error,detail FROM audit` +
		where + ` ORDER BY id DESC LIMIT ?`
	args = append(args, f.limit)
	rows, err := d.sql.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []proto.AuditRow{}
	for rows.Next() {
		var r proto.AuditRow
		var user, owner, ip, machine, method, session, errStr, detail sql.NullString
		var ok sql.NullInt64
		if err := rows.Scan(&r.ID, &r.Time, &r.Event, &user, &owner, &ip, &machine, &method, &session, &ok, &errStr, &detail); err != nil {
			return nil, err
		}
		r.User, r.Owner, r.IP = user.String, owner.String, ip.String
		r.Machine, r.Method, r.Session = machine.String, method.String, session.String
		r.Error, r.Detail = errStr.String, detail.String
		if ok.Valid {
			b := ok.Int64 != 0
			r.OK = &b
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// lastLogins returns each user's most recent successful-login time (unix
// seconds), derived from the audit log.
func (d *db) lastLogins() (map[string]int64, error) {
	rows, err := d.sql.Query(`SELECT "user", MAX(ts) FROM audit WHERE event='login_ok' AND "user"<>'' GROUP BY "user"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var u string
		var ts int64
		if err := rows.Scan(&u, &ts); err != nil {
			return nil, err
		}
		out[u] = ts / 1000
	}
	return out, rows.Err()
}

// ---- activity ----

func (d *db) insertActivity(user, ip string, e proto.ActivityEvent) error {
	now := time.Now()
	ts := e.T
	if ts <= 0 {
		ts = now.UnixMilli()
	}
	_, err := d.sql.Exec(`INSERT INTO activity(ts,time,"user",ip,route,target) VALUES(?,?,?,?,?,?)`,
		ts, now.UTC().Format(time.RFC3339Nano), user, ip, e.Route, e.Target)
	return err
}

func (d *db) queryActivity(f logFilter) ([]proto.ActivityRow, error) {
	f.norm()
	// activity has no owner/event/machine/method columns; drop them.
	af := logFilter{user: f.user, q: f.q, since: f.since, until: f.until, limit: f.limit, before: f.before}
	where, args := af.where([]string{"route", "target", `"user"`})
	q := `SELECT id,time,"user",ip,route,target FROM activity` + where + ` ORDER BY id DESC LIMIT ?`
	args = append(args, af.limit)
	rows, err := d.sql.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []proto.ActivityRow{}
	for rows.Next() {
		var r proto.ActivityRow
		var ip, target sql.NullString
		if err := rows.Scan(&r.ID, &r.Time, &r.User, &ip, &r.Route, &target); err != nil {
			return nil, err
		}
		r.IP, r.Target = ip.String, target.String
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- recordings ----

// recFilter filters the recordings listing.
type recFilter struct {
	owner, machine, session string
	since, until            int64 // unix seconds
	limit                   int
}

func (d *db) insertRecording(owner, machine, session, name string, start int64, cols, rows int, path string) (int64, error) {
	res, err := d.sql.Exec(`INSERT INTO recordings(owner,machine,"session",name,start,"end",bytes,cols,rows,path)
		VALUES(?,?,?,?,?,0,0,?,?,?)`, owner, machine, session, name, start, cols, rows, path)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (d *db) updateRecording(id int64, end, bytes int64) error {
	_, err := d.sql.Exec(`UPDATE recordings SET "end"=?, bytes=? WHERE id=?`, end, bytes, id)
	return err
}

func (d *db) insertRecFTS(recID, ts int64, body string) error {
	if body == "" {
		return nil
	}
	// Store CJK segmented into single-character tokens so substring queries
	// like "中文" match (FTS5's unicode61 tokenizer otherwise treats a run of
	// CJK as one indivisible token). ftsQuery segments the query to match.
	_, err := d.sql.Exec(`INSERT INTO rec_fts(body,rec_id,ts) VALUES(?,?,?)`, segmentCJK(body), recID, ts)
	return err
}

// isCJK reports whether r is a CJK/kana/hangul/fullwidth codepoint that the
// default FTS tokenizer would not split on.
func isCJK(r rune) bool {
	switch {
	case r >= 0x3040 && r <= 0x30FF, // Hiragana, Katakana
		r >= 0x3400 && r <= 0x4DBF,   // CJK Ext A
		r >= 0x4E00 && r <= 0x9FFF,   // CJK Unified
		r >= 0xF900 && r <= 0xFAFF,   // CJK Compatibility
		r >= 0xFF00 && r <= 0xFFEF,   // Halfwidth/Fullwidth forms
		r >= 0xAC00 && r <= 0xD7AF,   // Hangul syllables
		r >= 0x20000 && r <= 0x2FA1F: // CJK Ext B+ and compatibility supplement
		return true
	}
	return false
}

// segmentCJK surrounds every CJK codepoint with spaces so each becomes its own
// FTS token. ASCII words are left intact.
func segmentCJK(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	for _, r := range s {
		if isCJK(r) {
			b.WriteByte(' ')
			b.WriteRune(r)
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ftsQuery turns a user query into an FTS5 MATCH expression. A query with any
// CJK is segmented and wrapped as a phrase so the CJK characters must be
// adjacent (substring semantics); a pure-ASCII query passes through so normal
// FTS operators keep working.
func ftsQuery(q string) string {
	q = strings.TrimSpace(q)
	if q == "" {
		return q
	}
	hasCJK := false
	for _, r := range q {
		if isCJK(r) {
			hasCJK = true
			break
		}
	}
	if !hasCJK {
		return q
	}
	seg := strings.Join(strings.Fields(segmentCJK(q)), " ")
	seg = strings.ReplaceAll(seg, `"`, `""`)
	return `"` + seg + `"`
}

func (d *db) getRecording(id int64) (proto.RecordingView, string, bool, error) {
	var v proto.RecordingView
	var name sql.NullString
	var path string
	err := d.sql.QueryRow(`SELECT id,owner,machine,"session",name,start,"end",bytes,cols,rows,path FROM recordings WHERE id=?`, id).
		Scan(&v.ID, &v.Owner, &v.Machine, &v.Session, &name, &v.Start, &v.End, &v.Bytes, &v.Cols, &v.Rows, &path)
	if err == sql.ErrNoRows {
		return v, "", false, nil
	}
	if err != nil {
		return v, "", false, err
	}
	v.Name = name.String
	return v, path, true, nil
}

func (d *db) queryRecordings(f recFilter) ([]proto.RecordingView, error) {
	if f.limit <= 0 || f.limit > 500 {
		f.limit = 200
	}
	var cond []string
	var args []any
	add := func(c string, v any) { cond = append(cond, c); args = append(args, v) }
	if f.owner != "" {
		add("owner=?", f.owner)
	}
	if f.machine != "" {
		add("machine=?", f.machine)
	}
	if f.session != "" {
		add(`"session"=?`, f.session)
	}
	if f.since > 0 {
		add("start>=?", f.since)
	}
	if f.until > 0 {
		add("start<=?", f.until)
	}
	where := ""
	if len(cond) > 0 {
		where = " WHERE " + strings.Join(cond, " AND ")
	}
	q := `SELECT id,owner,machine,"session",name,start,"end",bytes,cols,rows FROM recordings` + where + ` ORDER BY start DESC, id DESC LIMIT ?`
	args = append(args, f.limit)
	rows, err := d.sql.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []proto.RecordingView{}
	for rows.Next() {
		var v proto.RecordingView
		var name sql.NullString
		if err := rows.Scan(&v.ID, &v.Owner, &v.Machine, &v.Session, &name, &v.Start, &v.End, &v.Bytes, &v.Cols, &v.Rows); err != nil {
			return nil, err
		}
		v.Name = name.String
		out = append(out, v)
	}
	return out, rows.Err()
}

// searchRecording returns the timestamps (unix ms) in recording id whose
// recorded text matches the FTS query q, oldest first.
func (d *db) searchRecording(id int64, q string) ([]int64, error) {
	rows, err := d.sql.Query(`SELECT ts FROM rec_fts WHERE rec_id=? AND rec_fts MATCH ? ORDER BY ts`, id, ftsQuery(q))
	if err != nil {
		// Only a malformed MATCH expression is a client error (400); any other
		// failure (locked, I/O, corrupt table) is a real server error (500).
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "fts5") || strings.Contains(msg, "syntax error") || strings.Contains(msg, "malformed match") {
			return nil, fmt.Errorf("%w: %v", errBadFTS, err)
		}
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var t int64
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// expiredRecordings returns ids+paths of closed recordings whose end is older
// than cutoff (unix seconds), for retention cleanup.
func (d *db) expiredRecordings(cutoff int64) (map[int64]string, error) {
	rows, err := d.sql.Query(`SELECT id,path FROM recordings WHERE "end">0 AND "end"<?`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var path string
		if err := rows.Scan(&id, &path); err != nil {
			return nil, err
		}
		out[id] = path
	}
	return out, rows.Err()
}

func (d *db) deleteRecording(id int64) error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM rec_fts WHERE rec_id=?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM recordings WHERE id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

var errBadFTS = fmt.Errorf("invalid search query")

// ---- events (Claude/Codex activity) ----

// insertEvent writes one activity event and returns its row id and whether the
// row was freshly inserted. name is the session's currently known display name;
// the display time is derived from ts.
//
// Delivery is at-least-once: an agent may resend an event it did not get an ack
// for across a reconnect. When the event carries an id (ev.ID), the insert is
// idempotent on (owner, machine, evid) via ON CONFLICT DO NOTHING, so a resend
// never produces a duplicate row. A second call with the same id reports
// inserted=false and the existing row's id. Id-less (legacy) events are always
// inserted, preserving the old behaviour.
func (d *db) insertEvent(owner, machine, name string, ev *proto.SessionEvent) (rowID int64, inserted bool, err error) {
	ts := ev.T
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	timeStr := time.UnixMilli(ts).UTC().Format(time.RFC3339Nano)
	res, err := d.sql.Exec(`INSERT INTO events(ts,time,owner,machine,"session",name,agent,type,notif,status,title,message,tool,command,evid)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(owner,machine,evid) WHERE evid <> '' DO NOTHING`,
		ts, timeStr, owner, machine, ev.Session, name, ev.Agent, ev.Type, ev.Notif, ev.Status, ev.Title, ev.Message, ev.Tool, ev.Command, ev.ID)
	if err != nil {
		return 0, false, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		id, _ := res.LastInsertId()
		return id, true, nil
	}
	// A duplicate was ignored: look up the existing row's id for the caller.
	var id int64
	if ev.ID != "" {
		_ = d.sql.QueryRow(`SELECT id FROM events WHERE owner=? AND machine=? AND evid=?`,
			owner, machine, ev.ID).Scan(&id)
	}
	return id, false, nil
}

// deleteEventsBefore removes activity events whose ts (unix millis) is older
// than cutoffMillis, returning how many rows were deleted.
func (d *db) deleteEventsBefore(cutoffMillis int64) (int64, error) {
	res, err := d.sql.Exec(`DELETE FROM events WHERE ts < ?`, cutoffMillis)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// eventFilter scopes GET /api/events. owner is always required (one user's
// machines); machine/session narrow further; before pages (rows newest first).
type eventFilter struct {
	owner, machine, session string
	typ                     string // event type, "" = any
	limit                   int    // <=200, default 50
	before                  int64  // id, 0 = none
}

// queryEvents returns a user's events newest first. Owner is left blank on each
// row; the handler sets it only for an admin cross-user query.
func (d *db) queryEvents(f eventFilter) ([]proto.EventView, error) {
	if f.limit <= 0 {
		f.limit = 50
	} else if f.limit > 200 {
		f.limit = 200
	}
	var cond []string
	var args []any
	if f.owner != "" { // empty = all owners (admin aggregate)
		cond = append(cond, "owner=?")
		args = append(args, f.owner)
	}
	if f.machine != "" {
		cond = append(cond, "machine=?")
		args = append(args, f.machine)
	}
	if f.session != "" {
		cond = append(cond, `"session"=?`)
		args = append(args, f.session)
	}
	if f.typ != "" {
		cond = append(cond, "type=?")
		args = append(args, f.typ)
	}
	if f.before > 0 {
		cond = append(cond, "id<?")
		args = append(args, f.before)
	}
	where := ""
	if len(cond) > 0 {
		where = " WHERE " + strings.Join(cond, " AND ")
	}
	q := `SELECT id,time,owner,machine,"session",name,agent,type,notif,status,title,message,tool,command FROM events` +
		where + ` ORDER BY id DESC LIMIT ?`
	args = append(args, f.limit)
	rows, err := d.sql.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []proto.EventView{}
	for rows.Next() {
		var v proto.EventView
		var name, agent, notif, status, title, message, tool, command sql.NullString
		if err := rows.Scan(&v.ID, &v.Time, &v.Owner, &v.Machine, &v.Session, &name, &agent,
			&v.Type, &notif, &status, &title, &message, &tool, &command); err != nil {
			return nil, err
		}
		v.Name, v.Agent = name.String, agent.String
		v.Notif, v.Status = notif.String, status.String
		v.Title, v.Message = title.String, message.String
		v.Tool, v.Command = tool.String, command.String
		out = append(out, v)
	}
	return out, rows.Err()
}

// ---- push subscriptions ----

// pushSub is one stored browser subscription.
type pushSub struct {
	endpoint, p256dh, auth string
}

// upsertPushSub stores (or refreshes the keys of) one user's subscription,
// keyed by its unique endpoint.
func (d *db) upsertPushSub(user, login, endpoint, p256dh, auth string) error {
	_, err := d.sql.Exec(`INSERT INTO push_subs("user",login,endpoint,p256dh,auth,created) VALUES(?,?,?,?,?,?)
		ON CONFLICT(endpoint) DO UPDATE SET "user"=excluded."user", login=excluded.login, p256dh=excluded.p256dh, auth=excluded.auth`,
		user, login, endpoint, p256dh, auth, time.Now().Unix())
	return err
}

// deletePushSub removes user's subscription by endpoint (used by unsubscribe
// and by dead-endpoint cleanup on 404/410).
func (d *db) deletePushSub(user, endpoint string) error {
	_, err := d.sql.Exec(`DELETE FROM push_subs WHERE "user"=? AND endpoint=?`, user, endpoint)
	return err
}

// deletePushSubsOfLogin removes what one login of user subscribed.
func (d *db) deletePushSubsOfLogin(user, login string) error {
	_, err := d.sql.Exec(`DELETE FROM push_subs WHERE "user"=? AND login=?`, user, login)
	return err
}

// deletePushSubsExcept removes user's subscriptions, sparing those of login
// keep (if non-empty).
func (d *db) deletePushSubsExcept(user, keep string) error {
	_, err := d.sql.Exec(`DELETE FROM push_subs WHERE "user"=? AND (?='' OR login<>?)`, user, keep, keep)
	return err
}

// listPushSubs returns all of a user's subscriptions.
func (d *db) listPushSubs(user string) ([]pushSub, error) {
	rows, err := d.sql.Query(`SELECT endpoint,p256dh,auth FROM push_subs WHERE "user"=?`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pushSub
	for rows.Next() {
		var s pushSub
		if err := rows.Scan(&s.endpoint, &s.p256dh, &s.auth); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
