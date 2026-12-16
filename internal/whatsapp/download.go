package whatsapp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
)

func (b *Device) removeCached(names ...string) error {
	if len(names) == 0 {
		return nil
	}
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	root, err := os.OpenRoot(filepath.Join(b.dir, "downloads"))
	if err != nil {
		return err
	}
	defer root.Close()
	var failures []error
	for _, name := range names {
		if err = root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func validCache(root *os.Root, name string, r *store.Record) (bool, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, errors.New("invalid download cache entry")
	}
	if info.Size() == 0 || r.Length != 0 && uint64(info.Size()) != r.Length {
		return false, nil
	}
	if len(r.Hash) == 0 {
		return r.Length > 0, nil
	}
	f, err := root.Open(name)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return false, err
	}
	return bytes.Equal(h.Sum(nil), r.Hash), nil
}

func (b *Device) download(ctx context.Context, r *store.Record, skipRetry bool) (string, error) {
	if r.GetMediaType() == "" {
		return "", errors.New("not a downloadable attachment; for replies use quoted_id")
	}
	name := r.CacheName()
	path := filepath.Join(b.dir, "downloads", name)
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	defer root.Close()
	if ok, err := validCache(root, name, r); err != nil {
		return "", err
	} else if ok {
		return path, nil
	}
	if r.GetDirectPath() == "" || len(r.Key) != 32 || len(r.Hash) != 32 || len(r.EncHash) != 32 {
		return "", errors.New("incomplete media metadata; request history from the phone")
	}
	tmp := ".part-" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	defer root.Remove(tmp)
	defer f.Close()
	err = b.network.DownloadToFile(ctx, r.Attachment, f)
	if errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410) {
		if skipRetry {
			return "", errors.New("attachment expired; phone retry skipped")
		}
		if err = b.refreshMedia(ctx, r); err != nil {
			return "", err
		}
		if err = f.Truncate(0); err != nil {
			return "", err
		}
		if _, err = f.Seek(0, 0); err != nil {
			return "", err
		}
		err = b.network.DownloadToFile(ctx, r.Attachment, f)
	}
	if err != nil {
		return "", errors.New("WhatsApp download failed; media may no longer be available")
	}
	if err = f.Close(); err != nil {
		return "", err
	}
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	latest, err := store.LoadRecord(ctx, b.db, r.Info.Chat, r.Info.ID)
	if err != nil {
		return "", err
	}
	if latest.Type == "" || latest.CacheName() != name {
		return "", errors.New("attachment changed during download")
	}
	if err = root.Rename(tmp, name); err != nil {
		return "", err
	}
	return path, nil
}

type retryKey struct{ chat, id string }

type mediaRecovery struct {
	done  chan struct{}
	reply chan error
	err   error
}

func (b *Device) refreshMedia(ctx context.Context, r *store.Record) error {
	key := retryKey{r.Info.Chat.String(), r.Info.ID}
	job := &mediaRecovery{done: make(chan struct{}), reply: make(chan error, 1)}
	if existing, loaded := b.retries.LoadOrStore(key, job); loaded {
		job = existing.(*mediaRecovery)
	} else {
		// The device owns the request. A disconnected waiter must not cancel it for others.
		original, mediaKey := r.Original(), r.Key
		b.recoveries.Go(func() {
			defer close(job.done)
			defer b.retries.Delete(key)
			recovery, cancel := context.WithTimeout(b.ctx, 45*time.Second)
			defer cancel()
			job.err = b.network.SendMediaRetryReceipt(recovery, &original, mediaKey)
			if job.err != nil {
				return
			}
			select {
			case job.err = <-job.reply:
			case <-recovery.Done():
				job.err = errors.New("phone did not respond in time; keep it online and retry later")
			}
		})
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-job.done:
		if job.err != nil {
			return job.err
		}
		latest, err := store.LoadRecord(ctx, b.db, r.Info.Chat, r.Info.ID)
		if err != nil {
			return err
		}
		if !bytes.Equal(latest.Hash, r.Hash) || !bytes.Equal(latest.Key, r.Key) {
			return errors.New("attachment changed during recovery")
		}
		r.DirectPath = latest.DirectPath
		return nil
	}
}

func (b *Device) mediaRetry(ctx context.Context, evt *events.MediaRetry) error {
	id, err := b.storedChat(ctx, evt.ChatID)
	if err != nil {
		return err
	}
	// Persist the response independently of the waiter: the phone can wake hours later.
	record, err := store.LoadRecord(ctx, b.db, id, evt.MessageID)
	if err == nil {
		if record.Type == "" || len(record.Key) != 32 || len(record.Hash) != 32 || record.Info.IsFromMe != evt.FromMe {
			err = errors.New("attachment no longer eligible for recovery")
		} else if !evt.SenderID.IsEmpty() && evt.SenderID.ToNonAD() != record.Original().Sender.ToNonAD() && evt.SenderID.ToNonAD() != record.Info.Sender {
			err = errors.New("attachment sender does not match the recovery response")
		} else if evt.Error == nil && len(evt.IV) != 12 {
			err = errors.New("incomplete media recovery response")
		} else {
			reply, decodeErr := whatsmeow.DecryptMediaRetryNotification(evt, record.Key)
			err = persistRetry(ctx, b.db, record, evt.Timestamp, reply, decodeErr)
		}
	}
	if current, ok := b.retries.Load(retryKey{id.String(), evt.MessageID}); ok {
		select {
		case current.(*mediaRecovery).reply <- err:
		default:
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

func persistRetry(ctx context.Context, db *sql.DB, r *store.Record, at time.Time, reply *waMmsRetry.MediaRetryNotification, err error) error {
	if err != nil {
		return err
	}
	if reply.GetResult() == waMmsRetry.MediaRetryNotification_NOT_FOUND {
		return whatsmeow.ErrMediaNotAvailableOnPhone
	}
	if reply.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS || reply.GetDirectPath() == "" ||
		(reply.GetStanzaID() != "" && reply.GetStanzaID() != r.Info.ID) {
		return errors.New("phone could not restore this attachment")
	}
	return r.UpdateDirectPath(ctx, db, reply.GetDirectPath(), at)
}
