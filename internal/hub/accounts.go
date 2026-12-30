package hub

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Events, recordings and push subscriptions are stored under the user name, but
// a name is not an account: it can be deleted and given to somebody else, also
// with the CLI and while the hub is not running. The hub therefore remembers
// which account (by creation time) each name's data belongs to and sets the
// data aside as soon as the name means a different account, or none.

const (
	userGenPrefix = "user:"       // meta key prefix: user:<name> -> creation time
	userGenInit   = "users_known" // meta key: accounts are being tracked
	archiveMark   = "#deleted-"   // never part of a valid user name (proto.UserRe)
)

// loginID identifies a login in fleet.db. key is already a hash of the cookie.
func loginID(key [32]byte) string { return hex.EncodeToString(key[:]) }

// reconcileAccounts sets aside the stored data of every account that no longer
// exists in cfg, plus that of the names in also. It returns the names it
// handled. The caller holds h.writeMu (or has not started serving yet).
func (h *Hub) reconcileAccounts(cfg *Config, also []string) []string {
	if len(cfg.Users) == 0 {
		return nil // an emptied or lost config must not relabel everything
	}
	stale, known, err := h.db.staleAccounts(cfg)
	if err != nil {
		h.log.Printf("hub: check deleted accounts: %v", err)
		return nil
	}
	for _, n := range also {
		stale[n] = true
	}
	var names []string
	failed := map[string]bool{}
	for name := range stale {
		names = append(names, name)
		h.rec.closeOwner(name)
		n, err := h.db.archiveAccount(name)
		if err != nil {
			failed[name] = true // retried on the next config change or start
			h.log.Printf("hub: set aside data of deleted user %s: %v", name, err)
		} else if n > 0 {
			h.log.Printf("hub: user %q was deleted; %d stored item(s) set aside for administrators", name, n)
		}
	}
	if err := h.db.rememberAccounts(cfg, known, failed); err != nil {
		h.log.Printf("hub: remember accounts: %v", err)
	}
	return names
}

// staleAccounts returns the names whose stored data does not belong to the
// account of that name in cfg, and the remembered creation times.
func (d *db) staleAccounts(cfg *Config) (stale map[string]bool, known map[string]string, err error) {
	stale, known = map[string]bool{}, map[string]string{}
	_, tracking, err := d.metaGet(userGenInit)
	if err != nil {
		return nil, nil, err
	}
	rows, err := d.sql.Query(`SELECT key,value FROM meta WHERE key LIKE ?`, userGenPrefix+"%")
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, nil, err
		}
		known[strings.TrimPrefix(k, userGenPrefix)] = v
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows.Close() // the pool has a single connection
	for name, gen := range known {
		if u, ok := cfg.User(name); !ok || strconv.FormatInt(u.Created, 10) != gen {
			stale[name] = true
		}
	}
	if tracking {
		// A new account: nothing stored under its name can be its own.
		for _, u := range cfg.Users {
			if _, ok := known[u.Name]; !ok {
				stale[u.Name] = true
			}
		}
	}
	// Left behind by accounts deleted before they were tracked.
	owners, err := d.sql.Query(`SELECT owner FROM events UNION SELECT owner FROM recordings UNION SELECT "user" FROM push_subs`)
	if err != nil {
		return nil, nil, err
	}
	defer owners.Close()
	for owners.Next() {
		var o string
		if err := owners.Scan(&o); err != nil {
			return nil, nil, err
		}
		if _, ok := cfg.User(o); !ok && !strings.Contains(o, archiveMark) {
			stale[o] = true
		}
	}
	return stale, known, owners.Err()
}

// archiveAccount files name's events and recordings under a name nobody can
// log in as (administrators still find them, retention still applies) and
// deletes its push subscriptions. It returns the number of rows affected.
func (d *db) archiveAccount(name string) (int64, error) {
	tx, err := d.sql.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	to := fmt.Sprintf("%s%s%d", name, archiveMark, time.Now().UnixMilli())
	var total int64
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE events SET owner=? WHERE owner=?`, []any{to, name}},
		{`UPDATE recordings SET owner=? WHERE owner=?`, []any{to, name}},
		{`DELETE FROM push_subs WHERE "user"=?`, []any{name}},
	} {
		res, err := tx.Exec(q.sql, q.args...)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return total, tx.Commit()
}

// rememberAccounts records the creation time of cfg's users and forgets the
// others, except the names in skip, which stay due.
func (d *db) rememberAccounts(cfg *Config, known map[string]string, skip map[string]bool) error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	set := func(k, v string) error {
		_, err := tx.Exec(`INSERT INTO meta(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v)
		return err
	}
	for _, u := range cfg.Users {
		if gen := strconv.FormatInt(u.Created, 10); !skip[u.Name] && known[u.Name] != gen {
			if err := set(userGenPrefix+u.Name, gen); err != nil {
				return err
			}
		}
	}
	for name := range known {
		if _, ok := cfg.User(name); !ok && !skip[name] {
			if _, err := tx.Exec(`DELETE FROM meta WHERE key=?`, userGenPrefix+name); err != nil {
				return err
			}
		}
	}
	if err := set(userGenInit, "1"); err != nil {
		return err
	}
	return tx.Commit()
}
