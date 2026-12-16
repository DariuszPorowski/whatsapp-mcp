package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type CachePlan struct {
	Files         int    `json:"files"`
	Bytes         int64  `json:"bytes"`
	Eligible      int    `json:"eligible"`
	EligibleBytes int64  `json:"eligibleBytes"`
	Token         string `json:"token,omitempty"`
	Removed       int    `json:"removed"`
}

// Select only files named by actual media rows. A changed preview requires
// another confirmation, even if the total size stayed the same.
func (a *Reader) Cache(ctx context.Context, dir string, days int, confirmation string) (CachePlan, error) {
	var plan CachePlan
	if days != 0 && days != 30 {
		return plan, errors.New("choose all cached downloads or those older than 30 days")
	}
	if err := a.checkIndex(ctx); err != nil {
		return plan, err
	}
	path := filepath.Join(dir, "downloads")
	stat, err := os.Lstat(path)
	if err != nil {
		return plan, err
	}
	if !stat.IsDir() {
		return plan, errors.New("unexpected downloads directory")
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return plan, err
	}
	defer root.Close()
	rows, err := a.db.QueryContext(ctx, `SELECT chat_jid,id,coalesce(filename,''),file_sha256 FROM messages
		WHERE media_type!='' AND kind NOT IN ('deleted','view_once') ORDER BY chat_jid,id`)
	if err != nil {
		return plan, err
	}
	defer rows.Close()
	hash := sha256.New()
	fmt.Fprintln(hash, days)
	cutoff := time.Now().AddDate(0, 0, -days)
	var candidates []os.FileInfo
	for rows.Next() {
		var chat, id, filename string
		var digest []byte
		if err = rows.Scan(&chat, &id, &filename, &digest); err != nil {
			return plan, err
		}
		name := cacheName(chat, id, filename, digest)
		info, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return plan, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		plan.Files++
		plan.Bytes += info.Size()
		if days > 0 && !info.ModTime().Before(cutoff) {
			continue
		}
		plan.Eligible++
		plan.EligibleBytes += info.Size()
		fmt.Fprintln(hash, name, info.Size(), info.ModTime().UnixNano())
		candidates = append(candidates, info)
	}
	if err = rows.Err(); err != nil {
		return plan, err
	}
	plan.Token = fmt.Sprintf("%x", hash.Sum(nil))
	if confirmation == "" {
		return plan, nil
	}
	if confirmation != plan.Token {
		return plan, errors.New("downloads changed; preview the cache again")
	}
	for _, old := range candidates {
		if err = ctx.Err(); err != nil {
			return plan, err
		}
		now, err := root.Lstat(old.Name())
		if err != nil || !os.SameFile(old, now) || !now.Mode().IsRegular() || old.Size() != now.Size() || !old.ModTime().Equal(now.ModTime()) {
			return plan, fmt.Errorf("downloads changed after removing %d files; preview again", plan.Removed)
		}
		if err = root.Remove(old.Name()); err != nil {
			return plan, fmt.Errorf("removed %d files: %w", plan.Removed, err)
		}
		plan.Removed++
	}
	plan.Token = ""
	return plan, nil
}

func Backup(ctx context.Context, dir string) (string, error) {
	folder := filepath.Join(dir, "backups")
	if err := os.MkdirAll(folder, 0700); err != nil {
		return "", err
	}
	if info, err := os.Lstat(folder); err != nil || !info.IsDir() {
		return "", errors.New("invalid backup directory")
	}
	path := filepath.Join(folder, "messages-"+time.Now().UTC().Format("20060102-150405")+"-"+rand.Text()+".db")
	if err := copyIndex(ctx, filepath.Join(dir, "messages.db"), path); err != nil {
		return "", err
	}
	return path, nil
}

func Restore(ctx context.Context, source, dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return errors.New("restore requires an empty WHATSAPP_STORE_DIR; existing files were not changed")
	}
	return copyIndex(ctx, source, filepath.Join(dir, "messages.db"))
}

// VACUUM INTO includes committed WAL pages without copying a live database
// file. Publish the snapshot only after SQLite has verified it.
func copyIndex(ctx context.Context, source, target string) error {
	absolute, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", dataSource(absolute, "mode=ro"))
	if err != nil {
		return err
	}
	defer db.Close()
	if err = (&Reader{db: db}).checkIndex(ctx); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".snapshot-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err = tmp.Close(); err != nil {
		return err
	}
	if _, err = db.ExecContext(ctx, "VACUUM INTO ?", tmp.Name()); err != nil {
		return err
	}
	snapshot, err := sql.Open("sqlite", dataSource(tmp.Name(), "mode=ro&immutable=1"))
	if err != nil {
		return err
	}
	defer snapshot.Close()
	var ok string
	if err = snapshot.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&ok); err != nil {
		return err
	}
	if ok != "ok" {
		return errors.New("index integrity check failed")
	}
	var count int
	if err = snapshot.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type='table' AND name IN
		('messages','chats','contacts','aliases','messages_fts','transcripts','sync_state','pending_edits')`).Scan(&count); err != nil {
		return err
	}
	if count != 8 {
		return errors.New("not a WhatsApp MCP message index")
	}
	if err = snapshot.Close(); err != nil {
		return err
	}
	return os.Link(tmp.Name(), target)
}
