package telegram

import (
	"slices"
	"strings"

	"dasyra/internal/app"
)

type Update struct {
	UpdateID int64    `json:"update_id"`
	Message  *Message `json:"message"`
}

type Message struct {
	MessageID int64 `json:"message_id"`
	From      struct {
		FirstName string `json:"first_name"`
		IsBot     bool   `json:"is_bot"`
	} `json:"from"`
	Chat struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	} `json:"chat"`
	Text      string  `json:"text"`
	Caption   string  `json:"caption"`
	Photo     []photo `json:"photo"`
	Document  *file   `json:"document"`
	Voice     *file   `json:"voice"`
	Audio     *file   `json:"audio"`
	VideoNote *file   `json:"video_note"`

	ForwardOrigin *origin        `json:"forward_origin"`
	ReplyTo       *Message       `json:"reply_to_message"`
	ExternalReply *externalReply `json:"external_reply"` // a message of another chat
	Quote         *struct {
		Text string `json:"text"`
	} `json:"quote"` // the part of the replied message the user picked
}

type chatName struct {
	Title string `json:"title"`
}

// origin is who wrote a forwarded message first: a user, a user who hides the account, a group or a channel.
type origin struct {
	SenderUser *struct {
		FirstName string `json:"first_name"`
		LastName  string `json:"last_name"`
	} `json:"sender_user"`
	SenderUserName string    `json:"sender_user_name"`
	SenderChat     *chatName `json:"sender_chat"`
	Chat           *chatName `json:"chat"`
}

func (o *origin) name() string {
	switch {
	case o == nil:
		return ""
	case o.SenderUser != nil:
		return strings.TrimSpace(o.SenderUser.FirstName + " " + o.SenderUser.LastName)
	case o.SenderChat != nil:
		return o.SenderChat.Title
	case o.Chat != nil:
		return o.Chat.Title
	}
	return orDefault(o.SenderUserName, "someone")
}

type externalReply struct {
	Origin *origin `json:"origin"`
	Photo  []photo `json:"photo"`
}

type photo struct {
	FileID        string `json:"file_id"`
	Width, Height int
}

type file struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
}

var imageTypes = []string{"image/jpeg", "image/png", "image/webp", "image/gif"}

// Incoming turns a Telegram message into what the inbox needs.
func (m *Message) Incoming() app.Incoming {
	in := app.Incoming{
		ChatID: m.Chat.ID, MessageID: m.MessageID, Private: m.Chat.Type == "private",
		FirstName: m.From.FirstName, Text: m.Text, ImageFileID: m.image(),
		ForwardedFrom: m.ForwardOrigin.name(), ReplyTo: m.replyTo(),
	}
	if in.Text == "" {
		in.Text = m.Caption
	}
	if d := m.Document; in.ImageFileID == "" && d != nil && (d.MimeType == "application/pdf" || strings.HasPrefix(d.MimeType, "text/")) {
		in.DocumentFileID, in.DocumentName = d.FileID, orDefault(d.FileName, "document")
	}
	for _, a := range []struct {
		f    *file
		name string
	}{{m.Voice, "voice.ogg"}, {m.Audio, "audio.mp3"}, {m.VideoNote, "video.mp4"}} {
		if a.f != nil && a.f.FileID != "" {
			in.AudioFileID, in.AudioFileName = a.f.FileID, orDefault(a.f.FileName, a.name)
			break
		}
	}
	return in
}

// replyTo is the message the user answered with this one, nil when it is not a reply.
func (m *Message) replyTo() *app.RepliedTo {
	var to *app.RepliedTo
	switch r := m.ReplyTo; {
	case r != nil:
		to = &app.RepliedTo{MessageID: r.MessageID, ByDasyra: r.From.IsBot, ForwardedFrom: r.ForwardOrigin.name(),
			Text: orDefault(r.Text, r.Caption), ImageFileID: r.image()}
	case m.ExternalReply != nil:
		to = &app.RepliedTo{ForwardedFrom: orDefault(m.ExternalReply.Origin.name(), "someone"), ImageFileID: (&Message{Photo: m.ExternalReply.Photo}).image()}
	default:
		return nil
	}
	if m.Quote != nil {
		to.Quote = m.Quote.Text
	}
	return to
}

// image picks the largest photo size up to ~1280px, enough for the model; image documents count too.
func (m *Message) image() string {
	if len(m.Photo) > 0 {
		best := m.Photo[0]
		for _, size := range m.Photo {
			if max(size.Width, size.Height) <= 1280 {
				best = size
			}
		}
		return best.FileID
	}
	if m.Document != nil && slices.Contains(imageTypes, m.Document.MimeType) {
		return m.Document.FileID
	}
	return ""
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
