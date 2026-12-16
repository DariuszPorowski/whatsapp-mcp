// Package bridge connects local clients to the long-running linked device.
package bridge

type Result = map[string]any

type Request struct {
	ApprovedHash       string   `json:"-"`
	ApprovedSequence   *int64   `json:"-"`
	Recipient          string   `json:"recipient,omitempty"`
	Chat               string   `json:"chat_jid,omitempty"`
	ID                 string   `json:"message_id,omitempty"`
	IDs                []string `json:"message_ids,omitempty"`
	Text               string   `json:"message,omitempty"`
	MediaPath          string   `json:"media_path,omitempty"`
	Voice              bool     `json:"voice,omitempty"`
	Sticker            bool     `json:"sticker,omitempty"`
	Reply              string   `json:"reply_to_message_id,omitempty"`
	Mentions           []string `json:"mentions,omitempty"`
	Emoji              string   `json:"emoji,omitempty"`
	Name               string   `json:"name,omitempty"`
	Participants       []string `json:"participants,omitempty"`
	Count              int      `json:"count,omitempty"`
	BeforeID           string   `json:"before_message_id,omitempty"`
	BeforeDate         string   `json:"before_date,omitempty"`
	SkipRetry          bool     `json:"skip_retry,omitempty"`
	Limit              int      `json:"limit,omitempty"`
	Page               int      `json:"page,omitempty"`
	Until              string   `json:"until,omitempty"`
	Options            []string `json:"options,omitempty"`
	MaxSelections      int      `json:"max_selections,omitempty"`
	Start              string   `json:"start_time,omitempty"`
	Typing             bool     `json:"typing,omitempty"`
	Action             string   `json:"action,omitempty"`
	PreviewURL         string   `json:"preview_url,omitempty"`
	PreviewTitle       string   `json:"preview_title,omitempty"`
	PreviewDescription string   `json:"preview_description,omitempty"`
}
