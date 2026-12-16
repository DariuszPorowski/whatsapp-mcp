package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/config"
)

// Workspace belongs to the local operator. Index backups must never restore
// permissions, pending sends or approval decisions.
type Workspace struct{ db *sql.DB }

func OpenWorkspace(dir string) (*Workspace, error) {
	db, err := OpenDB(filepath.Join(dir, "desktop.db"))
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS profiles(
		client TEXT PRIMARY KEY, id TEXT UNIQUE NOT NULL, mode TEXT NOT NULL, chats TEXT NOT NULL,
		version INTEGER NOT NULL, last_contact INTEGER, last_use INTEGER);
		CREATE TABLE IF NOT EXISTS connections(
		id TEXT NOT NULL, instance TEXT PRIMARY KEY, expires INTEGER NOT NULL);
		DELETE FROM connections WHERE expires<=unixepoch();
		CREATE TRIGGER IF NOT EXISTS revoke_presence AFTER UPDATE OF version ON profiles
		WHEN old.version!=new.version BEGIN DELETE FROM connections WHERE id=new.id; END;
		CREATE TABLE IF NOT EXISTS review_chats(chat TEXT PRIMARY KEY);
		CREATE TABLE IF NOT EXISTS checkpoints(chat TEXT PRIMARY KEY, seq INTEGER NOT NULL);
		CREATE TABLE IF NOT EXISTS reminders(
		id TEXT PRIMARY KEY,chat TEXT NOT NULL,message TEXT NOT NULL,note TEXT NOT NULL,due INTEGER NOT NULL,
		since INTEGER NOT NULL, UNIQUE(chat,message));
		CREATE TABLE IF NOT EXISTS drafts(
		id TEXT PRIMARY KEY,profile TEXT NOT NULL, version INTEGER NOT NULL, request_id TEXT NOT NULL,
		chat TEXT NOT NULL,body TEXT NOT NULL,path TEXT NOT NULL,digest TEXT NOT NULL,size INTEGER NOT NULL,
		created INTEGER NOT NULL,since INTEGER NOT NULL,state TEXT NOT NULL,result TEXT NOT NULL DEFAULT '',
		UNIQUE(profile,request_id));`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Workspace{db: db}, nil
}

func (w *Workspace) Close() error { return w.db.Close() }

type Profile struct {
	Client      string   `json:"client"`
	ID          string   `json:"id"`
	Mode        string   `json:"mode"`
	Chats       []string `json:"chats"`
	Version     int      `json:"version"`
	LastContact int64    `json:"lastContact"`
	LastUse     int64    `json:"lastUse"`
	Connected   bool     `json:"connected"`
}

func (a *Reader) Selected(ctx context.Context, chats []string) ([]string, error) {
	if len(chats) == 0 || len(chats) > 500 {
		return nil, errors.New("select 1 to 500 chats")
	}
	selected := make([]string, 0, len(chats))
	for _, raw := range chats {
		jid, err := a.Canonical(ctx, raw)
		if err != nil {
			return nil, err
		}
		if err = a.CheckAllowed(ctx, jid); err != nil {
			return nil, err
		}
		if _, err = config.NormalizeJID(jid); err != nil {
			return nil, errors.New("select direct chats or groups")
		}
		var exists bool
		if err = a.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM chats WHERE jid=?)", jid).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, errors.New("chat unavailable; refresh the picker")
		}
		selected = append(selected, jid)
	}
	slices.Sort(selected)
	return slices.Compact(selected), nil
}

func (w *Workspace) SaveProfile(ctx context.Context, reader *Reader, client, mode string, chats []string) (Profile, error) {
	switch client {
	case "claude", "codex", "copilot", "cursor", "antigravity", "generic":
	default:
		return Profile{}, errors.New("unknown MCP client")
	}
	if mode != "read" && mode != "draft" && mode != "approve" {
		return Profile{}, errors.New("invalid access mode")
	}
	selected, err := reader.Selected(ctx, chats)
	if err != nil {
		return Profile{}, err
	}
	raw, err := json.Marshal(selected)
	if err != nil {
		return Profile{}, err
	}
	var id string
	err = Transaction(ctx, w.db, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `INSERT INTO profiles(client,id,mode,chats,version) VALUES(?,?,?,?,1)
			ON CONFLICT(client) DO UPDATE SET mode=excluded.mode,chats=excluded.chats,
			version=profiles.version+(profiles.mode!=excluded.mode OR profiles.chats!=excluded.chats)
			RETURNING id`, client, rand.Text(), mode, string(raw)).Scan(&id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE drafts SET state='cancelled',body='',path='' WHERE profile=? AND
			version!=(SELECT version FROM profiles WHERE id=?) AND state IN ('draft','pending')`, id, id)
		return err
	})
	if err != nil {
		return Profile{}, err
	}
	return w.Profile(ctx, id)
}

func (w *Workspace) Revoke(ctx context.Context, id string) error {
	return Transaction(ctx, w.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM profiles WHERE id=?", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM connections WHERE id=?", id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE drafts SET state='cancelled',body='',path='' WHERE profile=? AND state IN ('draft','pending')`, id)
		return err
	})
}

func (w *Workspace) Profile(ctx context.Context, id string) (Profile, error) {
	var p Profile
	var raw string
	err := w.db.QueryRowContext(ctx, `SELECT client,id,mode,chats,version,coalesce(last_contact,0),coalesce(last_use,0),
		EXISTS(SELECT 1 FROM connections c WHERE c.id=profiles.id AND c.expires>unixepoch())
		FROM profiles WHERE id=?`, id).Scan(&p.Client, &p.ID, &p.Mode, &raw, &p.Version, &p.LastContact, &p.LastUse, &p.Connected)
	if errors.Is(err, sql.ErrNoRows) {
		return p, errors.New("client access revoked or missing; set up this client in WhatsApp MCP")
	}
	if err != nil {
		return p, err
	}
	if err = json.Unmarshal([]byte(raw), &p.Chats); err != nil {
		return p, err
	}
	if len(p.Chats) == 0 {
		return p, errors.New("no chats granted")
	}
	return p, nil
}

func (w *Workspace) Profiles(ctx context.Context) ([]Profile, error) {
	rows, err := w.db.QueryContext(ctx, "SELECT id FROM profiles ORDER BY client")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	out := []Profile{}
	for _, id := range ids {
		p, err := w.Profile(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func (p Profile) Scope(cfg config.Config) (config.Config, error) {
	allowed := map[string]bool{}
	for _, id := range p.Chats {
		if cfg.Allowed == nil || cfg.Allowed[id] {
			allowed[id] = true
		}
	}
	if len(allowed) == 0 {
		return cfg, errors.New("profile has no permitted chats")
	}
	cfg.Allowed, cfg.ReadOnly, cfg.Admin, cfg.Profile = allowed, true, false, p.ID
	return cfg, nil
}

func (w *Workspace) CheckVersion(ctx context.Context, p Profile) error {
	var current bool
	if err := w.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM profiles WHERE id=? AND version=?)", p.ID, p.Version).Scan(&current); err != nil {
		return err
	}
	if !current {
		return errors.New("access changed; restart the MCP client")
	}
	return nil
}

func (w *Workspace) Touch(ctx context.Context, p Profile, used bool) error {
	now := time.Now().Unix()
	res, err := w.db.ExecContext(ctx, `UPDATE profiles SET last_contact=?,last_use=CASE WHEN ? THEN ? ELSE last_use END
		WHERE id=? AND version=?`, now, used, now, p.ID, p.Version)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("access to %s changed; restart the MCP client", p.Client)
	}
	return nil
}

func (w *Workspace) Presence(ctx context.Context, p Profile, instance string, online bool) error {
	if !online {
		_, err := w.db.ExecContext(ctx, "DELETE FROM connections WHERE instance=?", instance)
		return err
	}
	_, err := w.db.ExecContext(ctx, `INSERT OR REPLACE INTO connections(id,instance,expires)
		SELECT id,?,unixepoch()+45 FROM profiles WHERE id=? AND version=?`, instance, p.ID, p.Version)
	return err
}
