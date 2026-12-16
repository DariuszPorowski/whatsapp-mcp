package whatsapp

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

	"github.com/DariuszPorowski/whatsapp-mcp/internal/bridge"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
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

func extract(e *events.Message) *store.Record {
	r := &store.Record{Info: e.Info, Kind: "text", Edited: e.IsEdit}
	m := e.Message
	if e.IsViewOnce || m.GetViewOnceMessage() != nil || m.GetViewOnceMessageV2() != nil || m.GetViewOnceMessageV2Extension() != nil {
		r.Kind, r.Content = "view_once", "[View once]"
		return r
	}
	// ParseWebMessage may already have stripped the edit envelope.
	if p := e.RawMessage.GetProtocolMessage(); p.GetType() == waE2E.ProtocolMessage_MESSAGE_EDIT {
		r.EditMS = p.GetTimestampMS()
	}
unwrap:
	for depth := 0; depth < 8; depth++ {
		switch {
		case m.GetAssociatedChildMessage() != nil:
			m = m.GetAssociatedChildMessage().GetMessage()
		case m.GetDocumentWithCaptionMessage() != nil:
			m = m.GetDocumentWithCaptionMessage().GetMessage()
		case m.GetEditedMessage() != nil:
			m = m.GetEditedMessage().GetMessage()
		case m.GetEphemeralMessage() != nil:
			m = m.GetEphemeralMessage().GetMessage()
		case m.GetViewOnceMessage() != nil || m.GetViewOnceMessageV2() != nil || m.GetViewOnceMessageV2Extension() != nil:
			r.Kind, r.Content = "view_once", "[View once]"
			return r
		case m.GetProtocolMessage() != nil:
			p := m.GetProtocolMessage()
			r.Info.ID = p.GetKey().GetID()
			switch p.GetType() {
			case waE2E.ProtocolMessage_REVOKE:
				r.Kind, r.Content = "deleted", "[Deleted]"
				return r
			case waE2E.ProtocolMessage_MESSAGE_EDIT:
				m, r.Edited, r.EditMS = p.GetEditedMessage(), true, p.GetTimestampMS()
			default:
				return nil
			}
		default:
			break unwrap
		}
	}
	var c *waE2E.ContextInfo
	video := cmp.Or(m.GetVideoMessage(), m.GetPtvMessage(), m.GetInstantVideoMessage())
	poll := cmp.Or(m.GetPollCreationMessage(), m.GetPollCreationMessageV2(), m.GetPollCreationMessageV3(),
		m.GetPollCreationMessageV4().GetMessage().GetPollCreationMessage(), m.GetPollCreationMessageV5(), m.GetPollCreationMessageV6())
	switch {
	case m.GetConversation() != "":
		r.Content = m.GetConversation()
	case m.GetExtendedTextMessage() != nil:
		t := m.GetExtendedTextMessage()
		r.Content, c = t.GetText(), t.GetContextInfo()
	case m.GetImageMessage() != nil:
		r.Content, c = m.GetImageMessage().GetCaption(), r.Attach("image", m.GetImageMessage())
	case video != nil:
		r.GIF = video.GetGifPlayback()
		r.Content, r.Duration, c = video.GetCaption(), video.GetSeconds(), r.Attach("video", video)
	case m.GetAudioMessage() != nil:
		a := m.GetAudioMessage()
		r.Duration, r.Voice, c = a.GetSeconds(), a.GetPTT(), r.Attach("audio", a)
	case m.GetStickerMessage() != nil:
		c = r.Attach("sticker", m.GetStickerMessage())
	case m.GetDocumentMessage() != nil:
		d := m.GetDocumentMessage()
		r.Filename = cmp.Or(d.GetFileName(), d.GetTitle())
		r.Content, c = d.GetCaption(), r.Attach("document", d)
	case m.GetReactionMessage() != nil:
		a := m.GetReactionMessage()
		r.ActivityMS = a.GetSenderTimestampMS()
		r.Kind, r.Content, r.QuotedID = "reaction", cmp.Or(a.GetText(), "[Reaction removed]"), a.GetKey().GetID()
	case poll != nil:
		var options []string
		for _, opt := range poll.GetOptions() {
			options = append(options, opt.GetOptionName())
		}
		data, _ := json.Marshal(options)
		r.Kind, r.Content, r.PollOptions, r.MaxSelections, c = "poll", poll.GetName(), string(data), int(poll.GetSelectableOptionsCount()), poll.GetContextInfo()
	case m.GetPollUpdateMessage() != nil:
		r.ActivityMS = m.GetPollUpdateMessage().GetSenderTimestampMS()
		r.Kind, r.Content, r.QuotedID = "vote", "[Poll vote]", m.GetPollUpdateMessage().GetPollCreationMessageKey().GetID()
	case m.GetEventMessage() != nil:
		a := m.GetEventMessage()
		r.Kind, r.Content, c = "event", lines(a.GetName(), time.Unix(a.GetStartTime(), 0).UTC().Format(time.RFC3339), a.GetDescription()), a.GetContextInfo()
		if a.GetIsCanceled() {
			r.Content = "[Cancelled] " + r.Content
		}
	case m.GetLocationMessage() != nil:
		l := m.GetLocationMessage()
		r.Kind, r.Content, c = "location", lines(l.GetName(), l.GetAddress(), fmt.Sprintf("%f,%f", l.GetDegreesLatitude(), l.GetDegreesLongitude())), l.GetContextInfo()
	case m.GetLiveLocationMessage() != nil:
		l := m.GetLiveLocationMessage()
		r.Kind, r.Content, c = "location", lines(l.GetCaption(), fmt.Sprintf("%f,%f", l.GetDegreesLatitude(), l.GetDegreesLongitude())), l.GetContextInfo()
	case m.GetContactMessage() != nil:
		a := m.GetContactMessage()
		r.Kind, r.Content, c = "contact", lines(a.GetDisplayName(), a.GetVcard()), a.GetContextInfo()
	case m.GetContactsArrayMessage() != nil:
		a := m.GetContactsArrayMessage()
		r.Kind, c = "contact", a.GetContextInfo()
		var names []string
		for _, card := range a.GetContacts() {
			names = append(names, card.GetDisplayName())
		}
		r.Content = lines(names...)
	case m.GetButtonsMessage() != nil:
		a := m.GetButtonsMessage()
		parts := []string{a.GetText(), a.GetContentText(), a.GetFooterText()}
		for _, button := range a.GetButtons() {
			parts = append(parts, button.GetButtonText().GetDisplayText())
		}
		r.Kind, r.Content, c = "buttons", lines(parts...), a.GetContextInfo()
	case m.GetButtonsResponseMessage() != nil:
		a := m.GetButtonsResponseMessage()
		r.Kind, r.Content, c = "button_reply", cmp.Or(a.GetSelectedDisplayText(), a.GetSelectedButtonID()), a.GetContextInfo()
	case m.GetListMessage() != nil:
		a := m.GetListMessage()
		parts := []string{a.GetTitle(), a.GetDescription(), a.GetButtonText()}
		for _, section := range a.GetSections() {
			for _, row := range section.GetRows() {
				parts = append(parts, row.GetTitle(), row.GetDescription())
			}
		}
		r.Kind, r.Content, c = "list", lines(parts...), a.GetContextInfo()
	case m.GetListResponseMessage() != nil:
		a := m.GetListResponseMessage()
		r.Kind, r.Content, c = "list_reply", cmp.Or(a.GetTitle(), a.GetSingleSelectReply().GetSelectedRowID()), a.GetContextInfo()
	case m.GetTemplateButtonReplyMessage() != nil:
		a := m.GetTemplateButtonReplyMessage()
		r.Kind, r.Content, c = "button_reply", cmp.Or(a.GetSelectedDisplayText(), a.GetSelectedID()), a.GetContextInfo()
	case m.GetTemplateMessage() != nil:
		a := m.GetTemplateMessage()
		h := cmp.Or(a.GetHydratedTemplate(), a.GetHydratedFourRowTemplate())
		r.Kind, r.Content, c = "template", lines(h.GetHydratedTitleText(), h.GetHydratedContentText(), h.GetHydratedFooterText(),
			a.GetInteractiveMessageTemplate().GetBody().GetText()), a.GetContextInfo()
	case m.GetInteractiveMessage() != nil:
		a := m.GetInteractiveMessage()
		r.Kind, r.Content, c = "interactive", lines(a.GetHeader().GetTitle(), a.GetBody().GetText(), a.GetFooter().GetText()), a.GetContextInfo()
	case m.GetInteractiveResponseMessage() != nil:
		a := m.GetInteractiveResponseMessage()
		r.Kind, r.Content, c = "interactive_reply", cmp.Or(a.GetBody().GetText(), a.GetNativeFlowResponseMessage().GetParamsJSON()), a.GetContextInfo()
	default:
		return nil
	}
	if r.Type != "" {
		r.Kind = r.Type
	}
	if c != nil {
		r.QuotedID, r.QuotedSender, r.Mentions = c.GetStanzaID(), c.GetParticipant(), c.GetMentionedJID()
	}

	if r.Content == "" && r.Type == "" {
		if r.Kind == "text" {
			return nil
		}
		r.Content = "[" + r.Kind + "]"
	}
	return r
}

func setVote(r *store.Record, vote *waE2E.PollVoteMessage) {
	if vote == nil {
		return
	}
	hashes, _ := json.Marshal(vote.GetSelectedOptions())
	r.VoteHashes = new(string(hashes))
}

func (b *Device) record(ctx context.Context, evt *events.Message) (*store.Record, error) {
	e := *evt
	if e.IsViewOnce {
		return extract(&e), nil
	}
	if enc := e.Message.GetSecretEncryptedMessage(); enc != nil {
		switch enc.GetSecretEncType() {
		case waE2E.SecretEncryptedMessage_MESSAGE_EDIT, waE2E.SecretEncryptedMessage_EVENT_EDIT, waE2E.SecretEncryptedMessage_POLL_EDIT:
			inner, err := b.network.DecryptSecretEncryptedMessage(ctx, &e)
			if err != nil {
				return nil, err
			}
			e.RawMessage = inner
			e.UnwrapRaw()
			e.IsEdit = true
			e.Info.ID = enc.GetTargetMessageKey().GetID()
		default:
			return nil, nil
		}
	}
	if e.Message.GetEncReactionMessage() != nil {
		reaction, err := b.client.DecryptReaction(ctx, &e)
		if err != nil {
			return nil, err
		}
		e.Message = &waE2E.Message{ReactionMessage: reaction}
	}
	r := extract(&e)
	if r != nil && r.Kind == "vote" {
		vote, err := b.network.DecryptPollVote(ctx, &e)
		if err == nil {
			setVote(r, vote)
		} else {
			log.Print("Poll update stored without choices; original poll unavailable")
		}
	}
	return r, nil
}

// WhatsApp still sends c.us addresses in phone mappings and business messages.
func canonicalJID(jid types.JID) types.JID {
	if jid.Server == types.LegacyUserServer {
		jid.Server = types.DefaultUserServer
	}
	return jid.ToNonAD()
}

func (b *Device) resolve(ctx context.Context, jid, alt types.JID) (types.JID, error) {
	jid = canonicalJID(jid)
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

func (b *Device) identity(ctx context.Context, tx *sql.Tx, jid, alt types.JID) (types.JID, error) {
	id, err := b.resolve(ctx, jid, alt)
	if err != nil {
		return id, err
	}
	if id.Server == types.DefaultUserServer {
		if jid.Server == types.HiddenUserServer {
			return id, store.SaveAlias(tx, jid.ToNonAD().String(), id.String())
		}
		if alt.Server == types.HiddenUserServer {
			return id, store.SaveAlias(tx, alt.ToNonAD().String(), id.String())
		}
	} else if id.Server == types.HiddenUserServer {
		pn, err := store.ResolveAlias(ctx, tx, id.String())
		if err != nil {
			return id, err
		}
		return types.ParseJID(pn)
	}
	return id, nil
}

func (b *Device) syncContacts(ctx context.Context) error {
	all, err := b.client.Store.Contacts.GetAllContacts(ctx)
	if err != nil {
		return err
	}
	return store.Transaction(ctx, b.db, func(tx *sql.Tx) error {
		// Mappings sometimes arrive after the messages they identify.
		lids, err := store.UnresolvedLIDs(tx)
		if err != nil {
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

func (b *Device) contact(ctx context.Context, tx *sql.Tx, j types.JID, info types.ContactInfo) error {
	id, err := b.identity(ctx, tx, j, types.EmptyJID)
	if err != nil {
		return err
	}
	for n, name := range []string{info.FullName, info.FirstName, info.BusinessName, info.PushName} {
		if strings.TrimSpace(name) != "" && name != id.User {
			return store.SaveContact(tx, id.String(), name, 5-n)
		}
	}
	return nil
}

func (b *Device) live(ctx context.Context, r *store.Record) error {
	if r == nil {
		return nil
	}
	if err := store.Transaction(ctx, b.db, func(tx *sql.Tx) error {
		return b.ingest(ctx, tx, r, "", r.Info.IsFromMe)
	}); err != nil {
		return err
	}
	if r.RemovedCache != "" {
		if err := b.removeCached(r.RemovedCache); err != nil {
			return err
		}
	}
	b.notify(r.Info.Chat, bridge.Result{"type": "message", "message_id": r.Info.ID, "is_from_me": r.Info.IsFromMe})
	return nil
}

func (b *Device) ingest(ctx context.Context, tx *sql.Tx, r *store.Record, name string, read bool) error {
	if r == nil {
		return nil
	}
	i := &r.Info
	if i.ID == "" || i.Timestamp.Unix() <= 0 {
		return errors.New("message without an ID or timestamp")
	}
	r.SourceChat, r.SourceSender = i.Chat.ToNonAD().String(), i.Sender.ToNonAD().String()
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
		if err = store.SaveContact(tx, i.Sender.String(), i.PushName, 1); err != nil {
			return err
		}
	}
	r.Read = read
	if i.IsGroup && r.Kind != "deleted" {
		r.MentionedMe = new(false)
		me, lid := b.client.Store.GetJID().ToNonAD(), b.client.Store.GetLID().ToNonAD()
		for _, raw := range r.Mentions {
			j, err := types.ParseJID(raw)
			if err != nil || j.IsEmpty() {
				continue
			}
			j = canonicalJID(j)
			if j == me || j == lid {
				*r.MentionedMe = true
				break
			}
			if j.Server == types.HiddenUserServer {
				alias, err := store.ResolveAlias(ctx, tx, j.String())
				if err != nil {
					return err
				}
				if alias == me.String() {
					*r.MentionedMe = true
					break
				}
			}
		}
	}
	return r.Save(tx, name)
}

func historyAlias(tx *sql.Tx, lid, pn string) error {
	if lid == "" || pn == "" {
		return nil
	}
	l, errL := types.ParseJID(lid)
	p, errP := types.ParseJID(pn)
	p = canonicalJID(p)
	if errL != nil || errP != nil || l.Server != types.HiddenUserServer || p.Server != types.DefaultUserServer || l.User == "" || p.User == "" {
		log.Print("Ignoring invalid historical contact mapping")
		return nil
	}
	return store.SaveAlias(tx, l.ToNonAD().String(), p.String())
}

func (b *Device) history(ctx context.Context, h *events.HistorySync) error {
	if err := store.Transaction(ctx, b.db, func(tx *sql.Tx) error {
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
			if err = store.SaveContact(tx, id.String(), person.GetPushname(), 1); err != nil {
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
		chat = canonicalJID(chat)
		name := cmp.Or(conv.GetDisplayName(), conv.GetName())
		if name == chat.User || name == chat.String() {
			name = ""
		}
		var removed []string
		err = store.Transaction(ctx, b.db, func(tx *sql.Tx) error {
			if err := historyAlias(tx, conv.GetLidJID(), conv.GetPnJID()); err != nil {
				return err
			}
			if conv.Archived != nil || conv.MuteEndTime != nil {
				id, err := b.identity(ctx, tx, chat, types.EmptyJID)
				if err != nil {
					return err
				}
				var until *int64
				if conv.MuteEndTime != nil {
					n := int64(conv.GetMuteEndTime())
					if n > 0 && n < 1e11 {
						n *= 1000
					}
					until = &n
				}
				if err = store.SetChatState(tx, id.String(), 0, conv.Archived, until); err != nil {
					return err
				}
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
				r, err := b.record(ctx, e)
				if err != nil {
					log.Print("Skipping unreadable message update during history sync")
					continue
				}
				if r != nil && r.Info.ID == "" {
					continue
				}
				if err = b.ingest(ctx, tx, r, name, read); err != nil {
					return err
				}
				if r == nil {
					continue
				}
				if r.RemovedCache != "" {
					removed = append(removed, r.RemovedCache)
				}
				if r.Info.IsFromMe && !r.Info.IsGroup {
					for _, receipt := range w.GetUserReceipt() {
						for kind, ts := range map[types.ReceiptType]int64{types.ReceiptTypeDelivered: receipt.GetReceiptTimestamp(), types.ReceiptTypeRead: receipt.GetReadTimestamp(), types.ReceiptTypePlayed: receipt.GetPlayedTimestamp()} {
							if err = store.Delivery(ctx, tx, r.Info.Chat, []string{r.Info.ID}, kind, time.Unix(ts, 0)); err != nil {
								return err
							}
						}
					}
				}
				for _, u := range w.GetPollUpdates() {
					if u.GetPollUpdateMessageKey().GetID() == "" || u.GetSenderTimestampMS() <= 0 {
						continue
					}
					v, err := b.client.ParseWebMessage(chat, &waWeb.WebMessageInfo{Key: u.GetPollUpdateMessageKey(), Message: &waE2E.Message{PollUpdateMessage: &waE2E.PollUpdateMessage{PollCreationMessageKey: w.GetKey(), SenderTimestampMS: u.SenderTimestampMS}}})
					if err != nil {
						continue
					}
					v.Info.Timestamp = time.UnixMilli(u.GetSenderTimestampMS())
					update := extract(v)
					if update == nil {
						continue
					}
					setVote(update, u.GetVote())
					if err = b.ingest(ctx, tx, update, name, !u.GetUnread()); err != nil {
						return err
					}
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
		if err = b.removeCached(removed...); err != nil {
			return err
		}
	}
	ts := time.Now().Unix()
	if _, err := b.db.ExecContext(ctx, "INSERT OR REPLACE INTO sync_state VALUES(1,?)", ts); err != nil {
		return err
	}
	b.lastSync.Store(ts)
	return nil
}
