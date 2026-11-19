package wechat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	// DefaultBaseURL is the default WeChat iLink Bot API endpoint.
	DefaultBaseURL = "https://ilinkai.weixin.qq.com"
	// DefaultCDNBaseURL is the default WeChat CDN media endpoint.
	DefaultCDNBaseURL = "https://novac2c.cdn.weixin.qq.com/c2c"
	// DefaultAcctwebOrigin is the default WeChat real-name authorization CGI origin.
	DefaultAcctwebOrigin = "https://weixin110.qq.com"
	// AcctwebCGIPath is the fixed path for real-name authorization CGI.
	AcctwebCGIPath = "/security/acct/botrealnameverifycgi"

	// DefaultBotType is the bot_type parameter for ilink QR login.
	DefaultBotType = "3"

	// Protocol identity constants per Tencent/openclaw-weixin docs/protocol.md.
	ilinkAppID         = "bot"
	channelVersion     = "3.0.0/clapbot"
	ilinkClientVersion = (3 << 16) | (0 << 8) | 0 // 0x00030000 = 196608
	defaultBotAgent    = "Clapbot/1.0"

	// StaleTokenErrCode indicates the bot session/token expired (-14).
	StaleTokenErrCode = -14
)

// MessageType constants.
const (
	MessageTypeNone = 0
	MessageTypeUser = 1
	MessageTypeBot  = 2
)

// MessageItemType constants.
const (
	MessageItemTypeNone           = 0
	MessageItemTypeText           = 1
	MessageItemTypeImage          = 2
	MessageItemTypeVoice          = 3
	MessageItemTypeFile           = 4
	MessageItemTypeVideo          = 5
	MessageItemTypeToolCallStart  = 11
	MessageItemTypeToolCallResult = 12
)

// MessageState constants.
const (
	MessageStateNew        = 0
	MessageStateGenerating = 1
	MessageStateFinish     = 2
)

// UploadMediaType constants for getuploadurl.
const (
	UploadMediaTypeImage = 1
	UploadMediaTypeVideo = 2
	UploadMediaTypeFile  = 3
	UploadMediaTypeVoice = 4
)

// TypingStatus constants for sendtyping.
const (
	TypingStatusTyping = 1
	TypingStatusCancel = 2
)

// FlexID decodes JSON uint64/int64 numbers or strings losslessly into a string.
// This avoids float64 precision loss for 64-bit WeChat message_id / msg_id / svr_id values.
type FlexID string

// UnmarshalJSON implements json.Unmarshaler.
func (id *FlexID) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*id = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		*id = FlexID(s)
		return nil
	}
	// Preserve exact decimal digits of numeric JSON IDs.
	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&num); err != nil {
		return fmt.Errorf("invalid flex id %s: %w", string(trimmed), err)
	}
	*id = FlexID(num.String())
	return nil
}

// String returns the underlying string identifier.
func (id FlexID) String() string {
	return strings.TrimSpace(string(id))
}

// BaseInfo is attached to every authenticated iLink Bot POST request.
type BaseInfo struct {
	ChannelVersion string `json:"channel_version,omitempty"`
	BotAgent       string `json:"bot_agent,omitempty"`
}

func buildBaseInfo() BaseInfo {
	return BaseInfo{
		ChannelVersion: channelVersion,
		BotAgent:       defaultBotAgent,
	}
}

// TextItem holds plain text content.
type TextItem struct {
	Text string `json:"text,omitempty"`
}

// CDNMedia describes a WeChat CDN media reference.
type CDNMedia struct {
	EncryptQueryParam string `json:"encrypt_query_param,omitempty"`
	AESKey            string `json:"aes_key,omitempty"`
	EncryptType       int    `json:"encrypt_type,omitempty"`
	FullURL           string `json:"full_url,omitempty"`
}

// ImageItem represents an image attachment item.
type ImageItem struct {
	Media       *CDNMedia `json:"media,omitempty"`
	ThumbMedia  *CDNMedia `json:"thumb_media,omitempty"`
	AESKey      string    `json:"aeskey,omitempty"` // 32-char hex string, takes precedence over media.aes_key on inbound
	URL         string    `json:"url,omitempty"`
	MidSize     int       `json:"mid_size,omitempty"`
	ThumbSize   int       `json:"thumb_size,omitempty"`
	ThumbHeight int       `json:"thumb_height,omitempty"`
	ThumbWidth  int       `json:"thumb_width,omitempty"`
	HDSize      int       `json:"hd_size,omitempty"`
}

// VoiceItem represents a voice message item.
type VoiceItem struct {
	Media         *CDNMedia `json:"media,omitempty"`
	EncodeType    int       `json:"encode_type,omitempty"`
	BitsPerSample int       `json:"bits_per_sample,omitempty"`
	SampleRate    int       `json:"sample_rate,omitempty"`
	Playtime      int       `json:"playtime,omitempty"`
	Text          string    `json:"text,omitempty"` // Server-provided voice-to-text transcript when present
}

// FileItem represents a generic file attachment item.
type FileItem struct {
	Media    *CDNMedia `json:"media,omitempty"`
	FileName string    `json:"file_name,omitempty"`
	MD5      string    `json:"md5,omitempty"`
	Len      string    `json:"len,omitempty"` // Plaintext byte length encoded as decimal string
}

// VideoItem represents a video attachment item.
type VideoItem struct {
	Media       *CDNMedia `json:"media,omitempty"`
	VideoSize   int       `json:"video_size,omitempty"`
	PlayLength  int       `json:"play_length,omitempty"`
	VideoMD5    string    `json:"video_md5,omitempty"`
	ThumbMedia  *CDNMedia `json:"thumb_media,omitempty"`
	ThumbSize   int       `json:"thumb_size,omitempty"`
	ThumbHeight int       `json:"thumb_height,omitempty"`
	ThumbWidth  int       `json:"thumb_width,omitempty"`
}

// RefMessage describes a quoted/referenced message inside a MessageItem.
type RefMessage struct {
	MessageItem *MessageItem `json:"message_item,omitempty"`
	Title       string       `json:"title,omitempty"`
	SvrID       FlexID       `json:"svr_id,omitempty"`
}

// MessageItem represents one content element inside a WeixinMessage.
type MessageItem struct {
	Type         int         `json:"type,omitempty"`
	CreateTimeMs int64       `json:"create_time_ms,omitempty"`
	UpdateTimeMs int64       `json:"update_time_ms,omitempty"`
	IsCompleted  bool        `json:"is_completed,omitempty"`
	MsgID        FlexID      `json:"msg_id,omitempty"`
	RefMsg       *RefMessage `json:"ref_msg,omitempty"`
	TextItem     *TextItem   `json:"text_item,omitempty"`
	ImageItem    *ImageItem  `json:"image_item,omitempty"`
	VoiceItem    *VoiceItem  `json:"voice_item,omitempty"`
	FileItem     *FileItem   `json:"file_item,omitempty"`
	VideoItem    *VideoItem  `json:"video_item,omitempty"`
}

// WeixinMessage represents an inbound or outbound WeChat message.
type WeixinMessage struct {
	Seq          int64         `json:"seq,omitempty"`
	MessageID    FlexID        `json:"message_id,omitempty"`
	FromUserID   string        `json:"from_user_id"`
	ToUserID     string        `json:"to_user_id,omitempty"`
	ClientID     string        `json:"client_id,omitempty"`
	CreateTimeMs int64         `json:"create_time_ms,omitempty"`
	UpdateTimeMs int64         `json:"update_time_ms,omitempty"`
	DeleteTimeMs int64         `json:"delete_time_ms,omitempty"`
	SessionID    string        `json:"session_id,omitempty"`
	GroupID      string        `json:"group_id,omitempty"`
	MessageType  int           `json:"message_type,omitempty"`
	MessageState int           `json:"message_state,omitempty"`
	ItemList     []MessageItem `json:"item_list,omitempty"`
	ContextToken string        `json:"context_token,omitempty"`
	RunID        string        `json:"run_id,omitempty"`
}

// EffectiveID returns the best stable message identifier for deduplication and logging.
func (m *WeixinMessage) EffectiveID() string {
	if id := m.MessageID.String(); id != "" {
		return id
	}
	for _, item := range m.ItemList {
		if id := item.MsgID.String(); id != "" {
			return id
		}
	}
	if m.Seq > 0 {
		return fmt.Sprintf("seq:%d", m.Seq)
	}
	return ""
}

// GetUpdatesReq is the request body for POST /ilink/bot/getupdates.
type GetUpdatesReq struct {
	GetUpdatesBuf string   `json:"get_updates_buf"`
	BaseInfo      BaseInfo `json:"base_info"`
}

// GetUpdatesResp is the response body for POST /ilink/bot/getupdates.
type GetUpdatesResp struct {
	Ret                  int             `json:"ret"`
	ErrCode              int             `json:"errcode"`
	ErrMsg               string          `json:"errmsg"`
	Msgs                 []WeixinMessage `json:"msgs"`
	GetUpdatesBuf        string          `json:"get_updates_buf"`
	LongPollingTimeoutMs int             `json:"longpolling_timeout_ms"`
}

// SendMessageReq is the request body for POST /ilink/bot/sendmessage.
type SendMessageReq struct {
	Msg      *WeixinMessage `json:"msg"`
	BaseInfo BaseInfo       `json:"base_info"`
}

// SendMessageResp is the response body for POST /ilink/bot/sendmessage.
type SendMessageResp struct {
	MessageID FlexID `json:"message_id"`
	Ret       int    `json:"ret"`
	ErrMsg    string `json:"errmsg"`
}

// GetUploadURLReq is the request body for POST /ilink/bot/getuploadurl.
type GetUploadURLReq struct {
	FileKey     string   `json:"filekey"`
	MediaType   int      `json:"media_type"`
	ToUserID    string   `json:"to_user_id"`
	RawSize     int      `json:"rawsize"`
	RawFileMD5  string   `json:"rawfilemd5"`
	FileSize    int      `json:"filesize"`
	NoNeedThumb bool     `json:"no_need_thumb"`
	AESKey      string   `json:"aeskey"`
	BaseInfo    BaseInfo `json:"base_info"`
}

// GetUploadURLResp is the response body for POST /ilink/bot/getuploadurl.
type GetUploadURLResp struct {
	UploadParam      string `json:"upload_param"`
	ThumbUploadParam string `json:"thumb_upload_param"`
	UploadFullURL    string `json:"upload_full_url"`
}

// GetConfigReq is the request body for POST /ilink/bot/getconfig.
type GetConfigReq struct {
	ILinkUserID  string   `json:"ilink_user_id"`
	ContextToken string   `json:"context_token,omitempty"`
	BaseInfo     BaseInfo `json:"base_info"`
}

// GetConfigResp is the response body for POST /ilink/bot/getconfig.
type GetConfigResp struct {
	Ret          int    `json:"ret"`
	ErrMsg       string `json:"errmsg"`
	TypingTicket string `json:"typing_ticket"`
}

// SendTypingReq is the request body for POST /ilink/bot/sendtyping.
type SendTypingReq struct {
	ILinkUserID  string   `json:"ilink_user_id"`
	TypingTicket string   `json:"typing_ticket"`
	Status       int      `json:"status"`
	BaseInfo     BaseInfo `json:"base_info"`
}

// NotifyReq is the request body for notifyStart / notifyStop.
type NotifyReq struct {
	BaseInfo BaseInfo `json:"base_info"`
}

// NotifyResp is the response body for notifyStart / notifyStop.
type NotifyResp struct {
	Ret    int    `json:"ret"`
	ErrMsg string `json:"errmsg"`
}

// QRCodeResp is the response body for POST /ilink/bot/get_bot_qrcode.
type QRCodeResp struct {
	QRCode           string `json:"qrcode"`
	QRCodeImgContent string `json:"qrcode_img_content"`
}

// QRStatusResp is the response body for GET /ilink/bot/get_qrcode_status.
type QRStatusResp struct {
	Status       string `json:"status"`
	BotToken     string `json:"bot_token"`
	ILinkBotID   string `json:"ilink_bot_id"`
	BaseURL      string `json:"baseurl"`
	ILinkUserID  string `json:"ilink_user_id"`
	RedirectHost string `json:"redirect_host"`
}
