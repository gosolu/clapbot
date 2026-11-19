package wechat

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/clapbot/internal/provider"
	"github.com/gosolu/clapbot/internal/runtime"
	"github.com/gosolu/clapbot/internal/store"
	"github.com/gosolu/react/provider/mock"
)

func TestWechatInboundTurnAndOutboundDelivery(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	router, _ := provider.NewRouter(cfg)
	router.RegisterProfile("default", config.ProfileConfig{Provider: "mock", Model: "mock-1"}, mock.New(
		mock.Text("收到！这是 *中文斜体* 和 **加粗**。"),
	))

	eng, err := runtime.NewEngine(cfg, nil, st, router)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	var (
		mu             sync.Mutex
		sentMessages   []SendMessageReq
		typingStatuses []int
		gotAuthHeader  string
		gotAppIDHeader string
	)

	// Prepare an encrypted image for inbound download testing.
	imgKey := []byte("1234567890abcdef")
	// Minimal valid PNG header bytes so http.DetectContentType identifies image/png.
	imgPlain := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d}
	imgCipher, err := encryptAESECB(imgPlain, imgKey)
	if err != nil {
		t.Fatalf("encrypt image: %v", err)
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuthHeader = r.Header.Get("Authorization")
		gotAppIDHeader = r.Header.Get("iLink-App-Id")
		mu.Unlock()

		switch r.URL.Path {
		case "/ilink/bot/getconfig":
			_ = json.NewEncoder(w).Encode(GetConfigResp{Ret: 0, TypingTicket: "ticket_abc"})
		case "/ilink/bot/sendtyping":
			var req SendTypingReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			typingStatuses = append(typingStatuses, req.Status)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0})
		case "/ilink/bot/sendmessage":
			var req SendMessageReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			sentMessages = append(sentMessages, req)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(SendMessageResp{Ret: 0, MessageID: "9007199254740993123"})
		case "/cdn/img":
			_, _ = w.Write(imgCipher)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	wxCfg := config.WechatConfig{
		Enabled:    true,
		BotToken:   "secret-wx-token",
		BaseURL:    srv.URL,
		CDNBaseURL: srv.URL + "/c2c",
		AccountID:  "bot@im.wechat",
	}
	bot := New(wxCfg, cfg.Layout.UploadsDir(), cfg.Layout.StateDir(), eng)
	bot.client.httpDo = func(_ context.Context, req *http.Request) (*http.Response, error) {
		return srv.Client().Do(req)
	}

	inbound := &WeixinMessage{
		MessageID:    FlexID("1234567890123456789"),
		FromUserID:   "wx_user_42",
		MessageType:  MessageTypeUser,
		ContextToken: "ctx_token_xyz",
		ItemList: []MessageItem{
			{
				Type:     MessageItemTypeText,
				TextItem: &TextItem{Text: "看看这张图"},
			},
			{
				Type: MessageItemTypeImage,
				ImageItem: &ImageItem{
					AESKey: hex.EncodeToString(imgKey),
					Media:  &CDNMedia{FullURL: srv.URL + "/cdn/img"},
				},
			},
		},
	}

	bot.handleInbound(ctx, inbound)

	mu.Lock()
	defer mu.Unlock()

	if gotAuthHeader != "Bearer secret-wx-token" {
		t.Fatalf("Authorization header = %q, want Bearer secret-wx-token", gotAuthHeader)
	}
	if gotAppIDHeader != "bot" {
		t.Fatalf("iLink-App-Id header = %q, want bot", gotAppIDHeader)
	}
	if len(sentMessages) != 1 {
		t.Fatalf("expected 1 sent message, got %d", len(sentMessages))
	}
	sent := sentMessages[0]
	if sent.Msg == nil || sent.Msg.ToUserID != "wx_user_42" || sent.Msg.ContextToken != "ctx_token_xyz" {
		t.Fatalf("unexpected outbound msg envelope: %+v", sent.Msg)
	}
	if len(sent.Msg.ItemList) != 1 || sent.Msg.ItemList[0].TextItem == nil {
		t.Fatalf("expected 1 text item in outbound msg")
	}
	// Verify CJK italic was stripped while bold was preserved.
	wantText := "收到！这是 中文斜体 和 **加粗**。"
	if got := sent.Msg.ItemList[0].TextItem.Text; got != wantText {
		t.Fatalf("outbound text = %q, want %q", got, wantText)
	}
	// Verify typing started (1) and cancelled (2).
	hasStart, hasCancel := false, false
	for _, s := range typingStatuses {
		if s == TypingStatusTyping {
			hasStart = true
		}
		if s == TypingStatusCancel {
			hasCancel = true
		}
	}
	if !hasStart || !hasCancel {
		t.Fatalf("expected typing start and cancel, got statuses=%v", typingStatuses)
	}
	// Verify context_token was persisted to state store.
	if bot.state.ContextToken("wx_user_42") != "ctx_token_xyz" {
		t.Fatalf("expected persisted context_token")
	}
}

func TestWechatSendFileRouting(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	var (
		mu             sync.Mutex
		sentMessages   []SendMessageReq
		uploadMediaTyp int
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/getuploadurl":
			var req GetUploadURLReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			uploadMediaTyp = req.MediaType
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(GetUploadURLResp{
				UploadFullURL: srv.URL + "/cdn/upload",
			})
		case "/cdn/upload":
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("x-encrypted-param", "dl_param_999")
			w.WriteHeader(http.StatusOK)
		case "/ilink/bot/sendmessage":
			var req SendMessageReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			sentMessages = append(sentMessages, req)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(SendMessageResp{Ret: 0, MessageID: "msg_file_1"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	bot := New(config.WechatConfig{
		Enabled:   true,
		BotToken:  "tok",
		BaseURL:   srv.URL,
		AccountID: "acct",
	}, tmp, tmp, nil)
	bot.client.httpDo = func(_ context.Context, req *http.Request) (*http.Response, error) {
		return srv.Client().Do(req)
	}
	bot.state.SetContextToken("u_file", "ctx_f1")

	pdfPath := filepath.Join(tmp, "report.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4 dummy"), 0o644); err != nil {
		t.Fatalf("write pdf: %v", err)
	}
	if err := bot.SendFile(ctx, "u_file", pdfPath, "Here is the report"); err != nil {
		t.Fatalf("SendFile(pdf): %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if uploadMediaTyp != UploadMediaTypeFile {
		t.Fatalf("upload media_type = %d, want %d (FILE)", uploadMediaTyp, UploadMediaTypeFile)
	}
	// Caption is sent first as TEXT, then FILE item.
	if len(sentMessages) != 2 {
		t.Fatalf("expected 2 messages (caption + file), got %d", len(sentMessages))
	}
	if sentMessages[0].Msg.ItemList[0].Type != MessageItemTypeText ||
		sentMessages[0].Msg.ItemList[0].TextItem.Text != "Here is the report" {
		t.Fatalf("expected caption text first, got %+v", sentMessages[0].Msg.ItemList[0])
	}
	fileItem := sentMessages[1].Msg.ItemList[0]
	if fileItem.Type != MessageItemTypeFile || fileItem.FileItem == nil || fileItem.FileItem.FileName != "report.pdf" {
		t.Fatalf("expected FILE item for report.pdf, got %+v", fileItem)
	}
	if fileItem.FileItem.Media.EncryptQueryParam != "dl_param_999" || fileItem.FileItem.Media.EncryptType != 1 {
		t.Fatalf("unexpected file CDN ref: %+v", fileItem.FileItem.Media)
	}
}

func TestWechatInboundSuperAgentTrigger(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfg.Mode = "superagent"
	cfg.SuperAgent.AcceptMode = "auto"
	cfg.Channels.Wechat.AllowedUsers = []string{"wx_owner_1"}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	router, _ := provider.NewRouter(cfg)
	router.RegisterProfile("default", config.ProfileConfig{Provider: "mock", Model: "mock"}, mock.New(
		mock.Text("OK"),
	))

	eng, err := runtime.NewEngine(cfg, nil, st, router)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Stub server so SendTyping doesn't hit network.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0})
	}))
	defer srv.Close()

	cfg.Channels.Wechat.BaseURL = srv.URL
	bot := New(cfg.Channels.Wechat, cfg.Layout.UploadsDir(), cfg.Layout.StateDir(), eng)
	bot.client.httpDo = func(_ context.Context, req *http.Request) (*http.Response, error) {
		return srv.Client().Do(req)
	}

	msg := &WeixinMessage{
		MessageID:    FlexID("8888"),
		FromUserID:   "wx_owner_1",
		MessageType:  MessageTypeUser,
		ContextToken: "ctx_sa",
		ItemList: []MessageItem{
			{Type: MessageItemTypeText, TextItem: &TextItem{Text: "Please audit the auth middleware"}},
		},
	}

	bot.handleInbound(ctx, msg)

	tr, err := eng.SuperAgent().Decide(ctx, "wechat:wx_owner_1:8888", "accept", "Test accept", nil)
	if err != nil {
		t.Fatalf("SuperAgent.Decide: %v", err)
	}
	if tr == nil || tr.TicketID == "" {
		t.Fatalf("expected ticket created for wechat trigger, got: %+v", tr)
	}
}

func TestFlexIDUnmarshal(t *testing.T) {
	raw := `{"message_id": 18446744073709551615, "msg_id": "9876543210123456789"}`
	var dst struct {
		MessageID FlexID `json:"message_id"`
		MsgID     FlexID `json:"msg_id"`
	}
	if err := json.Unmarshal([]byte(raw), &dst); err != nil {
		t.Fatalf("unmarshal FlexID: %v", err)
	}
	if dst.MessageID.String() != "18446744073709551615" {
		t.Fatalf("uint64 FlexID = %q", dst.MessageID)
	}
	if dst.MsgID.String() != "9876543210123456789" {
		t.Fatalf("string FlexID = %q", dst.MsgID)
	}
}

func TestVoiceTranscriptAndQuotedMessage(t *testing.T) {
	bot := New(config.WechatConfig{}, t.TempDir(), t.TempDir(), nil)
	msg := &WeixinMessage{
		MessageID:  FlexID("501"),
		FromUserID: "u1",
		ItemList: []MessageItem{
			{
				Type: MessageItemTypeVoice,
				RefMsg: &RefMessage{
					Title: "Earlier message",
					MessageItem: &MessageItem{
						Type:     MessageItemTypeText,
						TextItem: &TextItem{Text: "Deploy v2"},
					},
				},
				VoiceItem: &VoiceItem{Text: "Sounds good, go ahead!"},
			},
		},
	}
	text, parts := bot.extractInboundContent(context.Background(), msg)
	if len(parts) != 0 {
		t.Fatalf("expected no binary parts, got %d", len(parts))
	}
	if !strings.Contains(text, "Earlier message | Deploy v2") || !strings.Contains(text, "Sounds good, go ahead!") {
		t.Fatalf("unexpected extracted text: %q", text)
	}
}
