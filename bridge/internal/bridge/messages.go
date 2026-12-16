package bridge

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func lines(parts ...string) string {
	var nonempty []string
	for _, s := range parts {
		if s != "" {
			nonempty = append(nonempty, s)
		}
	}
	return strings.Join(nonempty, "\n")
}

func extract(e *events.Message) *record {
	r := &record{info: e.Info, kind: "text", edited: e.IsEdit}
	m := e.Message
	if e.IsViewOnce {
		r.kind, r.content = "view_once", "[View once]"
		return r
	}
	if p := m.GetProtocolMessage(); p != nil {
		r.info.ID = p.GetKey().GetID()
		switch p.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			r.kind, r.content = "deleted", "[Deleted]"
			return r
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			m, r.edited = p.GetEditedMessage(), true
		default:
			return nil
		}
	}
	var c *waE2E.ContextInfo
	video := cmp.Or(m.GetVideoMessage(), m.GetPtvMessage(), m.GetInstantVideoMessage())
	poll := cmp.Or(m.GetPollCreationMessage(), m.GetPollCreationMessageV2(), m.GetPollCreationMessageV3(),
		m.GetPollCreationMessageV4().GetMessage().GetPollCreationMessage(), m.GetPollCreationMessageV5(), m.GetPollCreationMessageV6())
	switch {
	case m.GetConversation() != "":
		r.content = m.GetConversation()
	case m.GetExtendedTextMessage() != nil:
		t := m.GetExtendedTextMessage()
		r.content, c = t.GetText(), t.GetContextInfo()
	case m.GetImageMessage() != nil:
		r.content, c = m.GetImageMessage().GetCaption(), r.attach("image", m.GetImageMessage())
	case video != nil:
		r.content, r.duration, c = video.GetCaption(), video.GetSeconds(), r.attach("video", video)
	case m.GetAudioMessage() != nil:
		a := m.GetAudioMessage()
		r.duration, r.voice, c = a.GetSeconds(), a.GetPTT(), r.attach("audio", a)
	case m.GetStickerMessage() != nil:
		c = r.attach("sticker", m.GetStickerMessage())
	case m.GetDocumentMessage() != nil:
		d := m.GetDocumentMessage()
		r.filename = cmp.Or(d.GetFileName(), d.GetTitle())
		r.content, c = d.GetCaption(), r.attach("document", d)
	case m.GetReactionMessage() != nil:
		a := m.GetReactionMessage()
		r.kind, r.content, r.quotedID = "reaction", cmp.Or(a.GetText(), "[Reaction removed]"), a.GetKey().GetID()
	case poll != nil:
		var options []string
		for _, opt := range poll.GetOptions() {
			options = append(options, opt.GetOptionName())
		}
		data, _ := json.Marshal(options)
		r.kind, r.content, r.pollOptions, r.maxSelections, c = "poll", poll.GetName(), string(data), int(poll.GetSelectableOptionsCount()), poll.GetContextInfo()
	case m.GetPollUpdateMessage() != nil:
		r.kind, r.content, r.quotedID = "vote", "[Poll vote]", m.GetPollUpdateMessage().GetPollCreationMessageKey().GetID()
	case m.GetEventMessage() != nil:
		a := m.GetEventMessage()
		r.kind, r.content, c = "event", lines(a.GetName(), time.Unix(a.GetStartTime(), 0).UTC().Format(time.RFC3339), a.GetDescription()), a.GetContextInfo()
		if a.GetIsCanceled() {
			r.content = "[Cancelled] " + r.content
		}
	case m.GetLocationMessage() != nil:
		l := m.GetLocationMessage()
		r.kind, r.content, c = "location", lines(l.GetName(), l.GetAddress(), fmt.Sprintf("%f,%f", l.GetDegreesLatitude(), l.GetDegreesLongitude())), l.GetContextInfo()
	case m.GetLiveLocationMessage() != nil:
		l := m.GetLiveLocationMessage()
		r.kind, r.content, c = "location", lines(l.GetCaption(), fmt.Sprintf("%f,%f", l.GetDegreesLatitude(), l.GetDegreesLongitude())), l.GetContextInfo()
	case m.GetContactMessage() != nil:
		a := m.GetContactMessage()
		r.kind, r.content, c = "contact", lines(a.GetDisplayName(), a.GetVcard()), a.GetContextInfo()
	case m.GetContactsArrayMessage() != nil:
		a := m.GetContactsArrayMessage()
		r.kind, c = "contact", a.GetContextInfo()
		var names []string
		for _, card := range a.GetContacts() {
			names = append(names, card.GetDisplayName())
		}
		r.content = lines(names...)
	case m.GetButtonsMessage() != nil:
		a := m.GetButtonsMessage()
		parts := []string{a.GetText(), a.GetContentText(), a.GetFooterText()}
		for _, button := range a.GetButtons() {
			parts = append(parts, button.GetButtonText().GetDisplayText())
		}
		r.kind, r.content, c = "buttons", lines(parts...), a.GetContextInfo()
	case m.GetButtonsResponseMessage() != nil:
		a := m.GetButtonsResponseMessage()
		r.kind, r.content, c = "button_reply", cmp.Or(a.GetSelectedDisplayText(), a.GetSelectedButtonID()), a.GetContextInfo()
	case m.GetListMessage() != nil:
		a := m.GetListMessage()
		parts := []string{a.GetTitle(), a.GetDescription(), a.GetButtonText()}
		for _, section := range a.GetSections() {
			for _, row := range section.GetRows() {
				parts = append(parts, row.GetTitle(), row.GetDescription())
			}
		}
		r.kind, r.content, c = "list", lines(parts...), a.GetContextInfo()
	case m.GetListResponseMessage() != nil:
		a := m.GetListResponseMessage()
		r.kind, r.content, c = "list_reply", cmp.Or(a.GetTitle(), a.GetSingleSelectReply().GetSelectedRowID()), a.GetContextInfo()
	case m.GetTemplateButtonReplyMessage() != nil:
		a := m.GetTemplateButtonReplyMessage()
		r.kind, r.content, c = "button_reply", cmp.Or(a.GetSelectedDisplayText(), a.GetSelectedID()), a.GetContextInfo()
	case m.GetTemplateMessage() != nil:
		a := m.GetTemplateMessage()
		h := cmp.Or(a.GetHydratedTemplate(), a.GetHydratedFourRowTemplate())
		r.kind, r.content, c = "template", lines(h.GetHydratedTitleText(), h.GetHydratedContentText(), h.GetHydratedFooterText(),
			a.GetInteractiveMessageTemplate().GetBody().GetText()), a.GetContextInfo()
	case m.GetInteractiveMessage() != nil:
		a := m.GetInteractiveMessage()
		r.kind, r.content, c = "interactive", lines(a.GetHeader().GetTitle(), a.GetBody().GetText(), a.GetFooter().GetText()), a.GetContextInfo()
	case m.GetInteractiveResponseMessage() != nil:
		a := m.GetInteractiveResponseMessage()
		r.kind, r.content, c = "interactive_reply", cmp.Or(a.GetBody().GetText(), a.GetNativeFlowResponseMessage().GetParamsJSON()), a.GetContextInfo()
	default:
		return nil
	}
	if c != nil {
		r.quotedID, r.quotedSender = c.GetStanzaID(), c.GetParticipant()
	}
	if r.content == "" && r.typ == "" {
		if r.kind == "text" {
			return nil
		}
		r.content = "[" + r.kind + "]"
	}
	return r
}

func (b *bridge) resolve(ctx context.Context, jid, alt types.JID) (types.JID, error) {
	jid = jid.ToNonAD()
	if jid.Server == types.LegacyUserServer {
		jid.Server = types.DefaultUserServer
	}
	if jid.Server != types.HiddenUserServer {
		return jid, nil
	}
	if alt.Server == types.DefaultUserServer {
		return alt.ToNonAD(), nil
	}
	pn, err := b.client.Store.LIDs.GetPNForLID(ctx, jid)
	if err != nil {
		return jid, err
	}
	if pn.IsEmpty() {
		return jid, nil
	}
	return pn.ToNonAD(), nil
}

func (b *bridge) identity(ctx context.Context, tx *sql.Tx, jid, alt types.JID) (types.JID, error) {
	id, err := b.resolve(ctx, jid, alt)
	if err != nil {
		return id, err
	}
	if id.Server == types.DefaultUserServer {
		if jid.Server == types.HiddenUserServer {
			return id, saveAlias(tx, jid.ToNonAD().String(), id.String())
		}
		if alt.Server == types.HiddenUserServer {
			return id, saveAlias(tx, alt.ToNonAD().String(), id.String())
		}
	} else if id.Server == types.HiddenUserServer {
		var pn string
		err = tx.QueryRow("SELECT pn FROM aliases WHERE lid=?", id.String()).Scan(&pn)
		if err == nil {
			return types.ParseJID(pn)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return id, err
		}
	}
	return id, nil
}

func (b *bridge) syncContacts(ctx context.Context) error {
	all, err := b.client.Store.Contacts.GetAllContacts(ctx)
	if err != nil {
		return err
	}
	return transaction(ctx, b.db, func(tx *sql.Tx) error {
		// Include legacy LID chats even if only the phone JID has a saved name.
		rows, err := tx.Query(`SELECT jid FROM chats WHERE jid LIKE '%@lid' UNION SELECT DISTINCT sender FROM messages WHERE sender LIKE '%@lid'`)
		if err != nil {
			return err
		}
		var lids []types.JID
		for rows.Next() {
			var jid types.JID
			if err = rows.Scan(&jid); err != nil {
				rows.Close()
				return err
			}
			lids = append(lids, jid)
		}
		if err = rows.Close(); err != nil {
			return err
		}
		if err = rows.Err(); err != nil {
			return err
		}
		for _, j := range lids {
			if _, err = b.identity(ctx, tx, j, types.EmptyJID); err != nil {
				return err
			}
		}
		for j, contact := range all {
			if err = b.contact(ctx, tx, j, contact); err != nil {
				return err
			}
		}
		return nil
	})
}

func (b *bridge) contact(ctx context.Context, tx *sql.Tx, j types.JID, info types.ContactInfo) error {
	id, err := b.identity(ctx, tx, j, types.EmptyJID)
	if err != nil {
		return err
	}
	for n, name := range []string{info.FullName, info.FirstName, info.BusinessName, info.PushName} {
		if strings.TrimSpace(name) != "" && name != id.User {
			return saveContact(tx, id.String(), name, 5-n)
		}
	}
	return nil
}

func (b *bridge) live(ctx context.Context, r *record) error {
	if r == nil {
		return nil
	}
	if err := transaction(ctx, b.db, func(tx *sql.Tx) error {
		return b.ingest(ctx, tx, r, "", r.info.IsFromMe)
	}); err != nil {
		return err
	}
	b.notify(r.info.Chat, result{"type": "message", "message_id": r.info.ID, "is_from_me": r.info.IsFromMe})
	return nil
}

func (b *bridge) ingest(ctx context.Context, tx *sql.Tx, r *record, name string, read bool) error {
	if r == nil {
		return nil
	}
	i := &r.info
	if i.ID == "" || i.Timestamp.Unix() <= 0 {
		return errors.New("message without an ID or timestamp")
	}
	r.sourceChat, r.sourceSender = i.Chat.ToNonAD().String(), i.Sender.ToNonAD().String()
	alt := i.RecipientAlt
	if !i.IsFromMe && !i.IsGroup {
		alt = i.SenderAlt
	}
	var err error
	i.Chat, err = b.identity(ctx, tx, i.Chat, alt)
	if err != nil {
		return err
	}
	i.Sender, err = b.identity(ctx, tx, i.Sender, i.SenderAlt)
	if err != nil {
		return err
	}
	if !i.IsFromMe && i.PushName != "" {
		if err = saveContact(tx, i.Sender.String(), i.PushName, 1); err != nil {
			return err
		}
	}
	r.read = read
	if r.edited || r.kind == "deleted" {
		// Edits refer to the existing row; they must not move it to the edit time.
		var result sql.Result
		if r.kind == "deleted" {
			result, err = tx.Exec(`UPDATE messages SET kind='deleted',content='[Deleted]',is_read=1,media_type=NULL,
				url=NULL,media_key=NULL,direct_path=NULL,filename=NULL,file_sha256=NULL,file_enc_sha256=NULL,
				file_length=NULL,mime_type=NULL,poll_options=NULL,duration=NULL,voice=NULL,quoted_id=NULL,quoted_sender=NULL
				WHERE chat_jid=? AND id=?`, i.Chat.String(), i.ID)
		} else {
			result, err = tx.Exec(`UPDATE messages SET content=?,edited=1 WHERE chat_jid=? AND id=? AND kind!='deleted'`,
				r.content, i.Chat.String(), i.ID)
		}
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 0 {
			return err
		}
	}
	return r.save(tx, name)
}

func historyAlias(tx *sql.Tx, lid, pn string) error {
	if lid == "" || pn == "" {
		return nil
	}
	l, errL := types.ParseJID(lid)
	p, errP := types.ParseJID(pn)
	if p.Server == types.LegacyUserServer {
		p.Server = types.DefaultUserServer
	}
	if errL != nil || errP != nil || l.Server != types.HiddenUserServer || p.Server != types.DefaultUserServer || l.User == "" || p.User == "" {
		log.Print("Ignoring invalid historical contact mapping")
		return nil
	}
	return saveAlias(tx, l.ToNonAD().String(), p.ToNonAD().String())
}

func (b *bridge) history(ctx context.Context, h *events.HistorySync) error {
	if err := transaction(ctx, b.db, func(tx *sql.Tx) error {
		for _, pair := range h.Data.GetPhoneNumberToLidMappings() {
			if err := historyAlias(tx, pair.GetLidJID(), pair.GetPnJID()); err != nil {
				return err
			}
		}
		for _, person := range h.Data.GetPushnames() {
			j, err := types.ParseJID(person.GetID())
			if err != nil || j.User == "" {
				continue
			}
			id, err := b.identity(ctx, tx, j, types.EmptyJID)
			if err != nil {
				return err
			}
			if err = saveContact(tx, id.String(), person.GetPushname(), 1); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, conv := range h.Data.GetConversations() {
		chat, err := types.ParseJID(conv.GetID())
		if err != nil || chat.User == "" {
			continue
		}
		if chat.Server == types.LegacyUserServer {
			chat.Server = types.DefaultUserServer
		}
		name := cmp.Or(conv.GetDisplayName(), conv.GetName())
		if name == chat.User || name == chat.String() {
			name = ""
		}
		err = transaction(ctx, b.db, func(tx *sql.Tx) error {
			if err := historyAlias(tx, conv.GetLidJID(), conv.GetPnJID()); err != nil {
				return err
			}
			unread := conv.GetUnreadCount()
			for _, item := range conv.GetMessages() {
				w := item.GetMessage()
				if w.GetKey().GetID() == "" || w.GetMessageTimestamp() == 0 || w.GetMessage() == nil {
					continue
				}
				e, err := b.client.ParseWebMessage(chat, w)
				if err != nil {
					log.Print("Skipping history item with invalid author or message")
					continue
				}
				if w.GetMessage().GetProtocolMessage().GetType() == waE2E.ProtocolMessage_MESSAGE_EDIT {
					e.IsEdit = true
				}
				if e.Info.ID == "" {
					continue
				}
				read := w.GetStatus() >= waWeb.WebMessageInfo_READ || unread == 0
				if !e.Info.IsFromMe && unread > 0 {
					unread--
				}
				r := extract(e)
				if r != nil && r.info.ID == "" {
					continue
				}
				if err = b.ingest(ctx, tx, r, name, read); err != nil {
					return err
				}
				for _, a := range w.GetReactions() {
					if a.GetKey().GetID() == "" || a.GetSenderTimestampMS() <= 0 {
						continue
					}
					reaction, err := b.client.ParseWebMessage(chat, &waWeb.WebMessageInfo{
						Key: a.GetKey(), Message: &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: w.GetKey(), Text: a.Text}},
					})
					if err != nil {
						continue
					}
					reaction.Info.Timestamp = time.UnixMilli(a.GetSenderTimestampMS())
					if err = b.ingest(ctx, tx, extract(reaction), name, !a.GetUnread()); err != nil {
						return err
					}
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	b.lastSync.Store(time.Now().Unix())
	return nil
}
