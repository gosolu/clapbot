package wechat

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gosolu/clapbot/internal/channels"
	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/clapbot/internal/runtime"
	"github.com/gosolu/clapbot/internal/superagent"
	"github.com/gosolu/react"
	"github.com/gosolu/xslog"
)

const (
	maxConsecutiveFailures = 3
	retryDelay             = 2 * time.Second
	backoffDelay           = 30 * time.Second
	typingKeepalivePeriod  = 5 * time.Second
	maxChunkRunes          = 3800
)

// Bot implements the WeChat (Weixin iLink Bot) channel over pure HTTPS JSON long-polling.
type Bot struct {
	cfg        config.WechatConfig
	uploadsDir string
	cdnBaseURL string
	engine     *runtime.Engine
	client     *Client
	state      *StateStore
	cfgCache   *configCache
	guard      *sessionGuard

	dedupMu sync.Mutex
	seenIDs map[string]time.Time

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

var (
	_ runtime.ChannelAdapter    = (*Bot)(nil)
	_ channels.MessageTransport = (*Bot)(nil)
)

// New creates a WeChat Bot channel adapter.
func New(cfg config.WechatConfig, uploadsDir, stateDir string, eng *runtime.Engine) *Bot {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	cdnBaseURL := strings.TrimRight(strings.TrimSpace(cfg.CDNBaseURL), "/")
	if cdnBaseURL == "" {
		cdnBaseURL = DefaultCDNBaseURL
	}
	return &Bot{
		cfg:        cfg,
		uploadsDir: filepath.Join(uploadsDir, "wechat"),
		cdnBaseURL: cdnBaseURL,
		engine:     eng,
		client:     NewClient(baseURL, cfg.BotToken, cfg.RouteTag),
		state:      NewStateStore(stateDir, cfg.AccountID),
		cfgCache:   newConfigCache(),
		guard:      newSessionGuard(),
		seenIDs:    map[string]time.Time{},
	}
}

// Name implements runtime.ChannelAdapter.
func (b *Bot) Name() string {
	return "wechat"
}

// Start implements runtime.ChannelAdapter.
func (b *Bot) Start(ctx context.Context) error {
	if !b.cfg.Enabled || strings.TrimSpace(b.cfg.BotToken) == "" {
		return nil
	}
	_ = os.MkdirAll(b.uploadsDir, 0o755)
	cctx, cancel := context.WithCancel(ctx)
	b.mu.Lock()
	b.cancel = cancel
	b.mu.Unlock()

	// Best-effort lifecycle notification (never blocks startup).
	go func() {
		nctx, ncancel := context.WithTimeout(cctx, 5*time.Second)
		defer ncancel()
		if resp, err := b.client.NotifyStart(nctx); err != nil {
			slog.WarnContext(ctx, "wechat notifyStart failed", "error", err)
		} else if resp != nil && resp.Ret != 0 {
			slog.WarnContext(ctx, "wechat notifyStart non-zero ret", "ret", resp.Ret, "errmsg", resp.ErrMsg)
		}
	}()

	b.wg.Go(func() {
		b.pollLoop(cctx)
	})
	slog.InfoContext(ctx, "started wechat long-polling channel", "account_id", b.cfg.AccountID)
	return nil
}

// Stop implements runtime.ChannelAdapter.
func (b *Bot) Stop() error {
	b.mu.Lock()
	cancel := b.cancel
	b.cancel = nil
	b.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	b.wg.Wait()

	// Best-effort lifecycle notification with a standalone short timeout.
	if b.cfg.Enabled && strings.TrimSpace(b.cfg.BotToken) != "" {
		nctx, ncancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer ncancel()
		if resp, err := b.client.NotifyStop(nctx); err != nil {
			slog.Warn("wechat notifyStop failed", "error", err)
		} else if resp != nil && resp.Ret != 0 {
			slog.Warn("wechat notifyStop non-zero ret", "ret", resp.Ret, "errmsg", resp.ErrMsg)
		}
	}
	return nil
}

func (b *Bot) pollLoop(ctx context.Context) {
	pollTimeout := defaultLongPollTimeout
	consecutiveFailures := 0

	for {
		if ctx.Err() != nil {
			return
		}
		if rem := b.guard.remaining(); rem > 0 {
			slog.WarnContext(ctx, "wechat session paused after stale token (-14)", "remaining", rem.Round(time.Second))
			if !sleepCtx(ctx, rem) {
				return
			}
			continue
		}

		resp, err := b.client.GetUpdates(ctx, b.state.Cursor(), pollTimeout)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			consecutiveFailures++
			slog.ErrorContext(ctx, "wechat getUpdates error", "attempt", consecutiveFailures, "error", err)
			delay := retryDelay
			if consecutiveFailures >= maxConsecutiveFailures {
				consecutiveFailures = 0
				delay = backoffDelay
			}
			if !sleepCtx(ctx, delay) {
				return
			}
			continue
		}

		if resp.LongPollingTimeoutMs > 0 {
			pollTimeout = time.Duration(resp.LongPollingTimeoutMs) * time.Millisecond
		}

		if resp.Ret != 0 || resp.ErrCode != 0 {
			if resp.Ret == StaleTokenErrCode || resp.ErrCode == StaleTokenErrCode {
				b.guard.pause(sessionPauseDuration)
				consecutiveFailures = 0
				slog.ErrorContext(ctx, "wechat bot token is stale (errcode=-14); pausing for 1h — run `clapbot wechat login` to re-authenticate",
					"ret", resp.Ret, "errcode", resp.ErrCode, "errmsg", resp.ErrMsg)
				if !sleepCtx(ctx, b.guard.remaining()) {
					return
				}
				continue
			}

			consecutiveFailures++
			slog.ErrorContext(ctx, "wechat getUpdates api error",
				"ret", resp.Ret, "errcode", resp.ErrCode, "errmsg", resp.ErrMsg, "attempt", consecutiveFailures)
			delay := retryDelay
			if consecutiveFailures >= maxConsecutiveFailures {
				consecutiveFailures = 0
				delay = backoffDelay
			}
			if !sleepCtx(ctx, delay) {
				return
			}
			continue
		}

		consecutiveFailures = 0
		if resp.GetUpdatesBuf != "" {
			b.state.SetCursor(resp.GetUpdatesBuf)
		}

		for i := range resp.Msgs {
			msg := resp.Msgs[i]
			if msg.MessageType != MessageTypeUser {
				continue
			}
			fromID := strings.TrimSpace(msg.FromUserID)
			if fromID == "" {
				continue
			}
			if msgID := msg.EffectiveID(); msgID != "" && b.isDuplicate(msgID) {
				continue
			}
			if !channels.IsAllowedUser(b.cfg.AllowedUsers, fromID) {
				slog.WarnContext(ctx, "wechat ignored unauthorized user", "from_user_id", fromID)
				continue
			}

			msgCopy := msg
			b.wg.Go(func() {
				b.handleInbound(ctx, &msgCopy)
			})
		}
	}
}

func (b *Bot) isDuplicate(id string) bool {
	b.dedupMu.Lock()
	defer b.dedupMu.Unlock()
	now := time.Now()
	if len(b.seenIDs) > 1000 {
		for k, ts := range b.seenIDs {
			if now.Sub(ts) > 10*time.Minute {
				delete(b.seenIDs, k)
			}
		}
	}
	if _, ok := b.seenIDs[id]; ok {
		return true
	}
	b.seenIDs[id] = now
	return false
}

func (b *Bot) handleInbound(ctx context.Context, msg *WeixinMessage) {
	chatID := strings.TrimSpace(msg.FromUserID)
	msgID := msg.EffectiveID()
	ctx = xslog.ContextAppendAttrs(ctx,
		slog.String("channel", "wechat"),
		slog.String("chat_id", chatID),
		slog.String("message_id", msgID),
	)

	if tok := strings.TrimSpace(msg.ContextToken); tok != "" {
		b.state.SetContextToken(chatID, tok)
	}

	text, parts := b.extractInboundContent(ctx, msg)
	if text == "" && len(parts) == 0 {
		return
	}

	if b.engine.IsSuperAgent() {
		b.handleInboundSuperAgent(ctx, msg, text)
		return
	}

	sid, err := b.engine.ResolveChannelSession(ctx, "wechat", chatID)
	if err != nil {
		slog.ErrorContext(ctx, "wechat resolve session error", "chat_id", chatID, "error", err)
		return
	}

	stopTyping := b.startTypingKeepalive(ctx, chatID)
	defer stopTyping()

	turnReq := runtime.TurnRequest{
		SessionID:        sid,
		Channel:          "wechat",
		ChatID:           chatID,
		Input:            text,
		Parts:            parts,
		DefaultWorkspace: b.engine.Config().Workspace(),
	}

	// WeChat iLink Bot does not support editing messages; always deliver in "final" mode.
	if err := channels.ExecuteChannelTurn(ctx, b.engine, b, turnReq, msgID, "final"); err != nil {
		slog.ErrorContext(ctx, "wechat channel turn failed", "chat_id", chatID, "error", err)
	}
}

func (b *Bot) extractInboundContent(ctx context.Context, msg *WeixinMessage) (string, []react.Part) {
	var textParts []string
	var parts []react.Part
	msgTag := sanitizeFilename(msg.EffectiveID())
	if msgTag == "" {
		msgTag = strconv.FormatInt(time.Now().UnixNano(), 10)
	}

	for idx, item := range msg.ItemList {
		// Prepend quoted/referenced message context if present.
		if quote := extractQuoteText(item.RefMsg); quote != "" {
			textParts = append(textParts, fmt.Sprintf("[Quoted message: %s]", quote))
		}

		switch item.Type {
		case MessageItemTypeText:
			if item.TextItem != nil {
				if t := strings.TrimSpace(item.TextItem.Text); t != "" {
					textParts = append(textParts, t)
				}
			}

		case MessageItemTypeImage:
			if item.ImageItem != nil && item.ImageItem.Media != nil {
				data, err := downloadCDNMedia(ctx, b.client, b.cdnBaseURL, item.ImageItem.Media, item.ImageItem.AESKey, defaultMaxMediaSize)
				if err != nil {
					slog.ErrorContext(ctx, "wechat failed to download image", "error", err)
					continue
				}
				mimeType := http.DetectContentType(data)
				if !strings.HasPrefix(mimeType, "image/") {
					mimeType = "image/jpeg"
				}
				ext := extFromMIME(mimeType, ".jpg")
				localPath := b.saveUpload(fmt.Sprintf("img_%s_%d%s", msgTag, idx, ext), data)
				parts = append(parts, react.ImageDataPart(mimeType, data))
				if localPath != "" {
					textParts = append(textParts, fmt.Sprintf("[Attached image saved at %s]", localPath))
				}
			}

		case MessageItemTypeVoice:
			if item.VoiceItem != nil {
				if transcript := strings.TrimSpace(item.VoiceItem.Text); transcript != "" {
					textParts = append(textParts, transcript)
					continue
				}
				if item.VoiceItem.Media != nil && strings.TrimSpace(item.VoiceItem.Media.AESKey) != "" {
					data, err := downloadCDNMedia(ctx, b.client, b.cdnBaseURL, item.VoiceItem.Media, "", defaultMaxMediaSize)
					if err != nil {
						slog.ErrorContext(ctx, "wechat failed to download voice", "error", err)
						continue
					}
					localPath := b.saveUpload(fmt.Sprintf("voice_%s_%d.silk", msgTag, idx), data)
					if localPath != "" {
						textParts = append(textParts, fmt.Sprintf("[Attached voice message saved at %s]", localPath))
					}
				}
			}

		case MessageItemTypeFile:
			if item.FileItem != nil && item.FileItem.Media != nil && strings.TrimSpace(item.FileItem.Media.AESKey) != "" {
				data, err := downloadCDNMedia(ctx, b.client, b.cdnBaseURL, item.FileItem.Media, "", defaultMaxMediaSize)
				if err != nil {
					slog.ErrorContext(ctx, "wechat failed to download file", "file_name", item.FileItem.FileName, "error", err)
					continue
				}
				fname := filepath.Base(strings.TrimSpace(item.FileItem.FileName))
				if fname == "" || fname == "." || fname == string(filepath.Separator) {
					fname = fmt.Sprintf("file_%s_%d.bin", msgTag, idx)
				}
				localPath := b.saveUpload(fname, data)
				if localPath != "" {
					textParts = append(textParts, fmt.Sprintf("[Attached file saved at %s]", localPath))
				}
			}

		case MessageItemTypeVideo:
			if item.VideoItem != nil && item.VideoItem.Media != nil && strings.TrimSpace(item.VideoItem.Media.AESKey) != "" {
				data, err := downloadCDNMedia(ctx, b.client, b.cdnBaseURL, item.VideoItem.Media, "", defaultMaxMediaSize)
				if err != nil {
					slog.ErrorContext(ctx, "wechat failed to download video", "error", err)
					continue
				}
				localPath := b.saveUpload(fmt.Sprintf("video_%s_%d.mp4", msgTag, idx), data)
				if localPath != "" {
					textParts = append(textParts, fmt.Sprintf("[Attached video saved at %s]", localPath))
				}
			}
		}
	}

	return strings.TrimSpace(strings.Join(textParts, "\n")), parts
}

func extractQuoteText(ref *RefMessage) string {
	if ref == nil {
		return ""
	}
	var segs []string
	if title := strings.TrimSpace(ref.Title); title != "" {
		segs = append(segs, title)
	}
	if ref.MessageItem != nil {
		switch ref.MessageItem.Type {
		case MessageItemTypeText:
			if ref.MessageItem.TextItem != nil {
				if t := strings.TrimSpace(ref.MessageItem.TextItem.Text); t != "" {
					segs = append(segs, t)
				}
			}
		case MessageItemTypeVoice:
			if ref.MessageItem.VoiceItem != nil && strings.TrimSpace(ref.MessageItem.VoiceItem.Text) != "" {
				segs = append(segs, strings.TrimSpace(ref.MessageItem.VoiceItem.Text))
			} else {
				segs = append(segs, "[语音]")
			}
		case MessageItemTypeImage:
			segs = append(segs, "[图片]")
		case MessageItemTypeFile:
			segs = append(segs, "[文件]")
		case MessageItemTypeVideo:
			segs = append(segs, "[视频]")
		}
	}
	return strings.Join(segs, " | ")
}

func (b *Bot) saveUpload(name string, data []byte) string {
	if err := os.MkdirAll(b.uploadsDir, 0o755); err != nil {
		return ""
	}
	localPath := filepath.Join(b.uploadsDir, filepath.Base(name))
	if err := os.WriteFile(localPath, data, 0o644); err != nil {
		return ""
	}
	return localPath
}

func (b *Bot) handleInboundSuperAgent(ctx context.Context, msg *WeixinMessage, text string) {
	chatID := strings.TrimSpace(msg.FromUserID)
	msgID := msg.EffectiveID()
	if msgID == "" {
		msgID = strconv.FormatInt(time.Now().UnixNano(), 10)
	}

	addressed := superagent.AddressDirect
	threadKey := fmt.Sprintf("wx:%s", chatID)
	if gid := strings.TrimSpace(msg.GroupID); gid != "" {
		threadKey = fmt.Sprintf("wx:%s", gid)
		if !strings.Contains(text, "@") && !strings.HasPrefix(text, "/") {
			addressed = superagent.AddressNone
		} else {
			addressed = superagent.AddressMention
		}
	}

	tr := superagent.Trigger{
		ID:     fmt.Sprintf("wechat:%s:%s", chatID, msgID),
		Source: "wechat",
		Thread: threadKey,
		Scope:  chatID,
		Actor: superagent.Actor{
			ID:      chatID,
			Name:    chatID,
			Aliases: []string{chatID},
			Bot:     false,
		},
		Addressed: addressed,
		Text:      text,
		Channel: superagent.ChannelAddress{
			Source:  "wechat",
			ChatID:  chatID,
			ReplyTo: msgID,
		},
		At: time.Now(),
	}

	b.SendTyping(ctx, chatID)
	res, err := b.engine.SuperAgent().Receive(ctx, tr)
	if err != nil {
		slog.ErrorContext(ctx, "wechat superagent receive error", "trigger_id", tr.ID, "error", err)
	} else {
		slog.InfoContext(ctx, "wechat superagent received trigger", "trigger_id", tr.ID, "disposition", string(res))
	}
}

func (b *Bot) startTypingKeepalive(ctx context.Context, chatID string) func() {
	if b.guard.isPaused() {
		return func() {}
	}
	ticket := b.cfgCache.getTypingTicket(ctx, b.client, chatID, b.state.ContextToken(chatID))
	if ticket == "" {
		return func() {}
	}

	tctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = b.client.SendTyping(tctx, chatID, ticket, TypingStatusTyping)
		ticker := time.NewTicker(typingKeepalivePeriod)
		defer ticker.Stop()
		for {
			select {
			case <-tctx.Done():
				return
			case <-ticker.C:
				_ = b.client.SendTyping(tctx, chatID, ticket, TypingStatusTyping)
			}
		}
	}()

	return func() {
		cancel()
		<-done
		cctx, ccancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer ccancel()
		_ = b.client.SendTyping(cctx, chatID, ticket, TypingStatusCancel)
	}
}

// SendTyping implements channels.MessageTransport.
func (b *Bot) SendTyping(ctx context.Context, chatID string) {
	if b.guard.isPaused() {
		return
	}
	ticket := b.cfgCache.getTypingTicket(ctx, b.client, chatID, b.state.ContextToken(chatID))
	if ticket == "" {
		return
	}
	_ = b.client.SendTyping(ctx, chatID, ticket, TypingStatusTyping)
}

// SendInitial implements channels.MessageTransport.
func (b *Bot) SendInitial(ctx context.Context, chatID, _ string, text string) (string, error) {
	return b.sendTextMessage(ctx, chatID, text)
}

// EditMessage implements channels.MessageTransport.
// WeChat iLink Bot does not support editing sent messages; falls back to sending a new message.
func (b *Bot) EditMessage(ctx context.Context, chatID, _ string, text string) error {
	_, err := b.sendTextMessage(ctx, chatID, text)
	return err
}

// SendChunk implements channels.MessageTransport.
func (b *Bot) SendChunk(ctx context.Context, chatID, text string) error {
	_, err := b.sendTextMessage(ctx, chatID, text)
	return err
}

// SendText implements runtime.ChannelAdapter.
func (b *Bot) SendText(ctx context.Context, chatID, text string) error {
	filtered := FilterMarkdown(text)
	for _, ch := range channels.ChunkText(filtered, maxChunkRunes) {
		if _, err := b.sendRawTextMessage(ctx, chatID, ch); err != nil {
			return err
		}
	}
	return nil
}

func (b *Bot) sendTextMessage(ctx context.Context, chatID, text string) (string, error) {
	filtered := FilterMarkdown(text)
	return b.sendRawTextMessage(ctx, chatID, filtered)
}

func (b *Bot) sendRawTextMessage(ctx context.Context, chatID, text string) (string, error) {
	if b.guard.isPaused() {
		return "", fmt.Errorf("wechat session paused after stale token (-14); run `clapbot wechat login`")
	}
	ctxTok := b.state.ContextToken(chatID)
	if ctxTok == "" {
		slog.WarnContext(ctx, "wechat sendMessage without cached context_token", "chat_id", chatID)
	}
	clientID := generateClientID()
	msg := &WeixinMessage{
		FromUserID:   "",
		ToUserID:     chatID,
		ClientID:     clientID,
		MessageType:  MessageTypeBot,
		MessageState: MessageStateFinish,
		ContextToken: ctxTok,
		ItemList: []MessageItem{
			{
				Type:     MessageItemTypeText,
				TextItem: &TextItem{Text: text},
			},
		},
	}
	resp, err := b.client.SendMessage(ctx, msg)
	if err != nil {
		return "", err
	}
	if resp != nil && resp.MessageID.String() != "" {
		return resp.MessageID.String(), nil
	}
	return clientID, nil
}

// SendFile implements runtime.ChannelAdapter.
// Routes by MIME type: image/* -> IMAGE, video/* -> VIDEO, other -> FILE.
// If caption is non-empty, sends it as a preceding TEXT message per openclaw-weixin convention.
func (b *Bot) SendFile(ctx context.Context, chatID, filePath, caption string) error {
	if b.guard.isPaused() {
		return fmt.Errorf("wechat session paused after stale token (-14); run `clapbot wechat login`")
	}
	mimeType := detectFileMIME(filePath)
	var (
		uploadType int
		buildItem  func(up *UploadedMediaInfo) MessageItem
	)
	switch {
	case strings.HasPrefix(mimeType, "image/"):
		uploadType = UploadMediaTypeImage
		buildItem = func(up *UploadedMediaInfo) MessageItem {
			return MessageItem{
				Type: MessageItemTypeImage,
				ImageItem: &ImageItem{
					Media:   up.CDNMediaRef(),
					MidSize: up.CiphertextSize,
				},
			}
		}
	case strings.HasPrefix(mimeType, "video/"):
		uploadType = UploadMediaTypeVideo
		buildItem = func(up *UploadedMediaInfo) MessageItem {
			return MessageItem{
				Type: MessageItemTypeVideo,
				VideoItem: &VideoItem{
					Media:     up.CDNMediaRef(),
					VideoSize: up.CiphertextSize,
				},
			}
		}
	default:
		uploadType = UploadMediaTypeFile
		fileName := filepath.Base(filePath)
		buildItem = func(up *UploadedMediaInfo) MessageItem {
			return MessageItem{
				Type: MessageItemTypeFile,
				FileItem: &FileItem{
					Media:    up.CDNMediaRef(),
					FileName: fileName,
					Len:      strconv.Itoa(up.PlaintextSize),
				},
			}
		}
	}

	uploaded, err := uploadMediaToCDN(ctx, b.client, b.cdnBaseURL, filePath, chatID, uploadType)
	if err != nil {
		return err
	}

	if capText := strings.TrimSpace(caption); capText != "" {
		if _, err := b.sendTextMessage(ctx, chatID, capText); err != nil {
			return err
		}
	}

	ctxTok := b.state.ContextToken(chatID)
	msg := &WeixinMessage{
		FromUserID:   "",
		ToUserID:     chatID,
		ClientID:     generateClientID(),
		MessageType:  MessageTypeBot,
		MessageState: MessageStateFinish,
		ContextToken: ctxTok,
		ItemList:     []MessageItem{buildItem(uploaded)},
	}
	_, err = b.client.SendMessage(ctx, msg)
	return err
}

func detectFileMIME(filePath string) string {
	ext := strings.ToLower(filepath.Ext(filePath))
	switch ext {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".bmp":
		return "image/bmp"
	case ".mp4":
		return "video/mp4"
	case ".mov":
		return "video/quicktime"
	case ".webm":
		return "video/webm"
	}
	if m := mime.TypeByExtension(ext); m != "" {
		if semi := strings.IndexByte(m, ';'); semi >= 0 {
			m = strings.TrimSpace(m[:semi])
		}
		return m
	}
	if f, err := os.Open(filePath); err == nil {
		defer func() { _ = f.Close() }()
		var buf [512]byte
		if n, _ := f.Read(buf[:]); n > 0 {
			return http.DetectContentType(buf[:n])
		}
	}
	return "application/octet-stream"
}

func extFromMIME(mimeType, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/bmp":
		return ".bmp"
	default:
		return fallback
	}
}

func generateClientID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "clapbot-wx-" + hex.EncodeToString(b[:])
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
