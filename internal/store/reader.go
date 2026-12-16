package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
	"modernc.org/sqlite"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/config"
)

type row = map[string]any

var ErrChatNotAllowed = errors.New("chat not allowed")

type Reader struct {
	db      *sql.DB
	allowed string
}

func (a *Reader) Close() error { return a.db.Close() }

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("fold", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		s, _ := args[0].(string)
		return cases.Fold().String(s), nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("name_fold", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		s, _ := args[0].(string)
		return strings.Map(func(r rune) rune {
			if unicode.Is(unicode.Mn, r) {
				return -1
			}
			if r == 'ł' {
				return 'l'
			}
			return r
		}, norm.NFD.String(cases.Fold().String(s))), nil
	})
}

func OpenReader(cfg config.Config) (*Reader, error) {
	var allowed string
	if len(cfg.Allowed) > 0 {
		ids, err := json.Marshal(slices.Collect(maps.Keys(cfg.Allowed)))
		if err != nil {
			return nil, err
		}
		allowed = string(ids)
	}
	path := filepath.Join(cfg.StoreDir, "messages.db")
	// Open lazily: discovery and bridge status must work before the first sync.
	db, err := sql.Open("sqlite", dataSource(path, "mode=ro&_pragma=query_only(1)"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	return &Reader{db: db, allowed: allowed}, nil
}

func (a *Reader) ContactNames(ctx context.Context, ids []string) (map[string]string, error) {
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := a.db.QueryContext(ctx, "SELECT jid,name FROM contacts WHERE jid IN (SELECT value FROM json_each(?))", string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := make(map[string]string)
	for rows.Next() {
		var jid, name string
		if err = rows.Scan(&jid, &name); err != nil {
			return nil, err
		}
		names[jid] = name
	}
	return names, rows.Err()
}

func (a *Reader) checkIndex(ctx context.Context) error {
	var version int
	if err := a.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("cannot read messages.db; start the bridge and check WHATSAPP_STORE_DIR: %w", err)
	}
	if version != schemaVersion {
		return fmt.Errorf("unsupported messages.db schema %d (expected %d); check WHATSAPP_STORE_DIR", version, schemaVersion)
	}
	return nil
}

var readOnlyJID = regexp.MustCompile(`^(?:[0-9]+@newsletter|status@broadcast)$`)

func (a *Reader) Canonical(ctx context.Context, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if readOnlyJID.MatchString(raw) {
		return raw, nil
	}
	id, err := config.NormalizeJID(raw)
	if err != nil {
		return "", err
	}
	return ResolveAlias(ctx, a.db, id)
}

// Resolve the whole allowlist in the same SQLite snapshot as the filtered rows.
const allowedChats = `SELECT coalesce(a.pn,j.value) FROM json_each(?) j LEFT JOIN aliases a ON a.lid=j.value`

func (a *Reader) CheckAllowed(ctx context.Context, raw string) error {
	if a.allowed == "" {
		return nil
	}
	id, err := config.NormalizeJID(raw)
	if err != nil {
		return err
	}
	var ok bool
	err = a.db.QueryRowContext(ctx, `SELECT coalesce((SELECT pn FROM aliases WHERE lid=?),?) IN (`+allowedChats+`)`, id, id, a.allowed).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrChatNotAllowed
	}
	return nil
}

type filter struct {
	clauses []string
	args    []any
}

func (f *filter) add(clause string, args ...any) {
	f.clauses = append(f.clauses, clause)
	f.args = append(f.args, args...)
}

func (f filter) where() string {
	if len(f.clauses) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(f.clauses, " AND ")
}

func (a *Reader) scoped(ctx context.Context, column string) (filter, error) {
	var f filter
	if err := a.checkIndex(ctx); err != nil {
		return f, err
	}
	if a.allowed != "" {
		f.add(column+" IN ("+allowedChats+")", a.allowed)
	}
	return f, nil
}

type Page struct {
	Limit  *int `json:"limit,omitempty" jsonschema:"Maximum results per page (1..100)"`
	Number int  `json:"page,omitempty" jsonschema:"Zero-based page number"`
	Offset *int `json:"offset,omitempty" jsonschema:"Resume a shortened result from next_offset instead of page"`
}

func (p Page) Start(defaultLimit int) int {
	return value(p.Offset, value(p.Limit, defaultLimit)*p.Number)
}

func value[T any](v *T, fallback T) T {
	if v == nil {
		return fallback
	}
	return *v
}

func (p Page) params(args []any, defaultLimit int) ([]any, error) {
	n := value(p.Limit, defaultLimit)
	if n < 1 || n > 100 || p.Number < 0 || p.Number > 1_000_000 {
		return nil, errors.New("limit must be 1..100 and page must be 0..1000000")
	}
	if p.Offset != nil && (p.Number != 0 || *p.Offset < 0 || *p.Offset > 100_000_000) {
		return nil, errors.New("use offset 0..100000000 instead of page")
	}
	return append(args, n, p.Start(defaultLimit)), nil
}

func date(raw string) (string, error) {
	for _, layout := range []string{time.RFC3339Nano, time.DateOnly, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02T15:04Z07:00"} {
		if dt, err := time.Parse(layout, strings.Replace(raw, " ", "T", 1)); err == nil {
			return dt.UTC().Format(TimeLayout), nil
		}
	}
	return "", errors.New("use an ISO-8601 date or timestamp")
}

func (a *Reader) each(ctx context.Context, query string, args []any, visit func(row) error) error {
	rows, err := a.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return err
	}
	values := make([]any, len(names))
	dest := make([]any, len(names))
	for i := range values {
		dest[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		item := make(row, len(names))
		for i, key := range names {
			v := values[i]
			switch key {
			case "is_from_me", "is_read", "edited", "voice", "last_is_from_me", "archived", "muted", "mentioned_me", "gif_playback":
				if v == nil || (key == "gif_playback" && v == int64(0)) {
					continue
				}
				if n, ok := v.(int64); ok {
					v = n != 0
				}
			case "delivered_at", "read_at", "played_at", "mute_until":
				if v == nil {
					continue
				}
			case "timestamp", "last_message_time":
				if dt, ok := v.(time.Time); ok {
					v = dt.UTC().Format(TimeLayout)
				}
			case "poll_options":
				if v != nil && v != "" {
					raw, ok := v.(string)
					if !ok {
						return errors.New("invalid poll options in messages.db")
					}
					var options []string
					if err = json.Unmarshal([]byte(raw), &options); err != nil {
						return err
					}
					v = options
				}
			}
			item[key] = v
		}
		if v := item["poll_options"]; v == nil || v == "" {
			delete(item, "poll_options")
			delete(item, "max_selections")
		}
		if err := visit(item); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (a *Reader) rows(ctx context.Context, query string, args []any) ([]row, error) {
	out := []row{}
	err := a.each(ctx, query, args, func(r row) error { out = append(out, r); return nil })
	return out, err
}

func First(rows []row, err error) (row, error) {
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return row{"result": nil}, nil
	}
	return rows[0], nil
}

type ContactSearch struct {
	Page
	Query string `json:"query"`
}

func (a *Reader) Contacts(ctx context.Context, in ContactSearch) ([]row, error) {
	f, err := a.scoped(ctx, "jid")
	if err != nil {
		return nil, err
	}
	f.add("(jid LIKE '%@s.whatsapp.net' OR jid LIKE '%@lid')")
	phone := in.Query
	if strings.ContainsAny(phone, "0123456789") {
		phone = strings.NewReplacer("+", "", " ", "", "(", "", ")", "", "-", "").Replace(phone)
	}
	f.add("(instr(name_fold(name),name_fold(?)) OR instr(jid,?))", in.Query, phone)
	f.args = append(f.args, in.Query, in.Query)
	args, err := in.Page.params(f.args, 50)
	if err != nil {
		return nil, err
	}
	return a.rows(ctx, `WITH people AS (
		SELECT jid,name FROM contacts UNION ALL
		SELECT jid,name FROM chats WHERE NOT EXISTS (SELECT 1 FROM contacts WHERE contacts.jid=chats.jid))
		SELECT jid,name,CASE WHEN jid LIKE '%@s.whatsapp.net' THEN substr(jid,1,instr(jid,'@')-1) END AS phone_number
		FROM people`+f.where()+" ORDER BY fold(name)=fold(?) DESC,instr(fold(name),fold(?))>0 DESC,fold(name),jid LIMIT ? OFFSET ?", args)
}

const chatName = `coalesce(person.name,nullif(c.name,''),c.jid)`
const senderName = `CASE WHEN m.is_from_me THEN 'Me' ELSE coalesce(sender.name,nullif(direct.name,''),m.sender) END`
const senderJoins = ` LEFT JOIN contacts sender ON sender.jid=m.sender LEFT JOIN chats direct ON direct.jid=m.sender`
const unread = `is_from_me=0 AND is_read=0`

type ChatList struct {
	Page
	Query       string `json:"query,omitempty"`
	IncludeLast *bool  `json:"include_last_message,omitempty" jsonschema:"Include latest message fields (default true)"`
	Sort        string `json:"sort_by,omitempty" jsonschema:"last_active (default) or name"`
	Unread      bool   `json:"unread_only,omitempty"`
}

type ChatFilter struct {
	ChatList
	Exact, Contact string
	Coverage       bool
	DirectOrGroup  bool
}

func (a *Reader) Chats(ctx context.Context, in ChatFilter) ([]row, error) {
	f, err := a.scoped(ctx, "c.jid")
	if err != nil {
		return nil, err
	}
	if in.Query != "" {
		f.add("(instr(name_fold("+chatName+"),name_fold(?)) OR instr(c.jid,?))", in.Query, strings.TrimPrefix(in.Query, "+"))
	}
	if in.DirectOrGroup {
		f.add("(c.jid LIKE '%@g.us' OR c.jid LIKE '%@s.whatsapp.net' OR c.jid LIKE '%@lid')")
	}
	if in.Exact != "" {
		f.add("c.jid=?", in.Exact)
	}
	if in.Contact != "" {
		f.add("(c.jid=? OR c.jid IN (SELECT chat_jid FROM messages WHERE sender=?))", in.Contact, in.Contact)
	}
	if in.Unread {
		f.add("EXISTS(SELECT 1 FROM messages WHERE chat_jid=c.jid AND " + unread + ")")
	}
	fields := `SELECT c.jid,` + chatName + ` AS name,c.last_message_time,
		c.archived, (c.mute_until_ms=-1 OR c.mute_until_ms>unixepoch('subsec')*1000) AS muted,
		CASE WHEN c.mute_until_ms>0 THEN strftime('%Y-%m-%dT%H:%M:%fZ',c.mute_until_ms/1000.0,'unixepoch') END AS mute_until,
		(SELECT count(*) FROM messages WHERE chat_jid=c.jid AND ` + unread + `) AS unread_count`
	joins := ` FROM chats c LEFT JOIN contacts person ON person.jid=c.jid`
	if in.Coverage {
		fields += `,(SELECT count(*) FROM messages WHERE chat_jid=c.jid) AS message_count,
			(SELECT min(timestamp) FROM messages WHERE chat_jid=c.jid) AS oldest,
			(SELECT max(timestamp) FROM messages WHERE chat_jid=c.jid) AS newest`
	}
	if !in.Coverage && value(in.IncludeLast, true) {
		fields += `,m.id AS last_message_id,m.content AS last_message,m.kind AS last_message_type,
			m.sender AS last_sender,` + senderName + ` AS last_sender_name,m.is_from_me AS last_is_from_me`
		joins += ` LEFT JOIN messages m ON m.rowid=(
			SELECT rowid FROM messages WHERE chat_jid=c.jid ORDER BY timestamp DESC,id DESC LIMIT 1)` + senderJoins
	} else {
		fields += `,NULL AS last_message_id,NULL AS last_message,NULL AS last_message_type,
			NULL AS last_sender,NULL AS last_sender_name,NULL AS last_is_from_me`
	}
	order := "c.last_message_time DESC"
	switch in.Sort {
	case "name":
		order = "fold(" + chatName + ")"
	case "", "last_active":
	default:
		return nil, errors.New("sort_by must be last_active or name")
	}
	if in.Query != "" {
		order = "fold(" + chatName + ")=fold(?) DESC,instr(fold(" + chatName + "),fold(?))>0 DESC," + order
		f.args = append(f.args, in.Query, in.Query)
	}
	args, err := in.Page.params(f.args, 20)
	if err != nil {
		return nil, err
	}
	return a.rows(ctx, fields+joins+f.where()+" ORDER BY "+order+",c.jid LIMIT ? OFFSET ?", args)
}
