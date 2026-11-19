package wechat

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

const (
	cdnUploadMaxRetries = 3
	defaultMaxMediaSize = 100 * 1024 * 1024 // 100 MiB
)

// aesECBPaddedSize returns the AES-128-ECB ciphertext byte length with PKCS#7 padding.
func aesECBPaddedSize(plaintextSize int) int {
	return ((plaintextSize / aes.BlockSize) + 1) * aes.BlockSize
}

// encryptAESECB encrypts plaintext with AES-128-ECB and PKCS#7 padding.
func encryptAESECB(plaintext, key []byte) ([]byte, error) {
	if len(key) != 16 {
		return nil, fmt.Errorf("aes-128 key must be 16 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	padLen := aes.BlockSize - (len(plaintext) % aes.BlockSize)
	padded := make([]byte, len(plaintext)+padLen)
	copy(padded, plaintext)
	for i := len(plaintext); i < len(padded); i++ {
		padded[i] = byte(padLen)
	}
	out := make([]byte, len(padded))
	for off := 0; off < len(padded); off += aes.BlockSize {
		block.Encrypt(out[off:off+aes.BlockSize], padded[off:off+aes.BlockSize])
	}
	return out, nil
}

// decryptAESECB decrypts ciphertext with AES-128-ECB and validates/removes PKCS#7 padding.
func decryptAESECB(ciphertext, key []byte) ([]byte, error) {
	if len(key) != 16 {
		return nil, fmt.Errorf("aes-128 key must be 16 bytes, got %d", len(key))
	}
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("invalid aes-ecb ciphertext length %d", len(ciphertext))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(ciphertext))
	for off := 0; off < len(ciphertext); off += aes.BlockSize {
		block.Decrypt(out[off:off+aes.BlockSize], ciphertext[off:off+aes.BlockSize])
	}
	padLen := int(out[len(out)-1])
	if padLen <= 0 || padLen > aes.BlockSize || padLen > len(out) {
		return nil, fmt.Errorf("invalid pkcs7 padding length %d", padLen)
	}
	for i := len(out) - padLen; i < len(out); i++ {
		if int(out[i]) != padLen {
			return nil, errors.New("invalid pkcs7 padding bytes")
		}
	}
	return out[:len(out)-padLen], nil
}

// parseAESKey parses CDNMedia.aes_key which may be base64 of either:
//   - 16 raw bytes, or
//   - 32 ASCII hex characters representing 16 raw bytes.
func parseAESKey(aesKeyBase64 string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(aesKeyBase64))
	if err != nil {
		return nil, fmt.Errorf("base64 decode aes_key: %w", err)
	}
	if len(raw) == 16 {
		return raw, nil
	}
	if len(raw) == 32 {
		decoded, err := hex.DecodeString(string(raw))
		if err == nil && len(decoded) == 16 {
			return decoded, nil
		}
	}
	return nil, fmt.Errorf("aes_key must decode to 16 raw bytes or 32-char hex string, got %d bytes", len(raw))
}

func buildCDNDownloadURL(cdnBaseURL, encryptQueryParam string) string {
	base := strings.TrimRight(strings.TrimSpace(cdnBaseURL), "/")
	if base == "" {
		base = DefaultCDNBaseURL
	}
	return fmt.Sprintf("%s/download?encrypted_query_param=%s", base, url.QueryEscape(encryptQueryParam))
}

func buildCDNUploadURL(cdnBaseURL, uploadParam, fileKey string) string {
	base := strings.TrimRight(strings.TrimSpace(cdnBaseURL), "/")
	if base == "" {
		base = DefaultCDNBaseURL
	}
	return fmt.Sprintf("%s/upload?encrypted_query_param=%s&filekey=%s", base, url.QueryEscape(uploadParam), url.QueryEscape(fileKey))
}

// UploadedMediaInfo holds metadata returned after encrypting and uploading a file to WeChat CDN.
type UploadedMediaInfo struct {
	FileKey                     string
	DownloadEncryptedQueryParam string
	AESKeyHex                   string
	PlaintextSize               int
	CiphertextSize              int
}

// CDNMediaRef builds the CDNMedia object sent inside ImageItem/VideoItem/FileItem.
// Per openclaw-weixin, outgoing senders base64-encode the 32-char hex AES key string.
func (u *UploadedMediaInfo) CDNMediaRef() *CDNMedia {
	return &CDNMedia{
		EncryptQueryParam: u.DownloadEncryptedQueryParam,
		AESKey:            base64.StdEncoding.EncodeToString([]byte(u.AESKeyHex)),
		EncryptType:       1,
	}
}

func uploadMediaToCDN(
	ctx context.Context,
	client *Client,
	cdnBaseURL string,
	filePath string,
	toUserID string,
	mediaType int,
) (*UploadedMediaInfo, error) {
	plaintext, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("read file %s: %w", filePath, err)
	}
	return uploadBytesToCDN(ctx, client, cdnBaseURL, plaintext, toUserID, mediaType)
}

func uploadBytesToCDN(
	ctx context.Context,
	client *Client,
	cdnBaseURL string,
	plaintext []byte,
	toUserID string,
	mediaType int,
) (*UploadedMediaInfo, error) {
	rawSize := len(plaintext)
	sum := md5.Sum(plaintext)
	rawMD5 := hex.EncodeToString(sum[:])
	cipherSize := aesECBPaddedSize(rawSize)

	var fileKeyBytes [16]byte
	if _, err := rand.Read(fileKeyBytes[:]); err != nil {
		return nil, fmt.Errorf("generate filekey: %w", err)
	}
	fileKey := hex.EncodeToString(fileKeyBytes[:])

	aesKey := make([]byte, 16)
	if _, err := rand.Read(aesKey); err != nil {
		return nil, fmt.Errorf("generate aeskey: %w", err)
	}
	aesKeyHex := hex.EncodeToString(aesKey)

	upResp, err := client.GetUploadURL(ctx, GetUploadURLReq{
		FileKey:     fileKey,
		MediaType:   mediaType,
		ToUserID:    toUserID,
		RawSize:     rawSize,
		RawFileMD5:  rawMD5,
		FileSize:    cipherSize,
		NoNeedThumb: true,
		AESKey:      aesKeyHex,
	})
	if err != nil {
		return nil, fmt.Errorf("getUploadUrl: %w", err)
	}

	uploadURL := strings.TrimSpace(upResp.UploadFullURL)
	if uploadURL == "" {
		if strings.TrimSpace(upResp.UploadParam) == "" {
			return nil, errors.New("getUploadUrl returned neither upload_full_url nor upload_param")
		}
		uploadURL = buildCDNUploadURL(cdnBaseURL, upResp.UploadParam, fileKey)
	}

	ciphertext, err := encryptAESECB(plaintext, aesKey)
	if err != nil {
		return nil, fmt.Errorf("encrypt media: %w", err)
	}

	var lastErr error
	for attempt := 1; attempt <= cdnUploadMaxRetries; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, bytes.NewReader(ciphertext))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/octet-stream")

		resp, err := client.doRequest(ctx, req)
		if err != nil {
			lastErr = err
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()

		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			errMsg := resp.Header.Get("x-error-message")
			if errMsg == "" {
				errMsg = strings.TrimSpace(string(body))
			}
			return nil, fmt.Errorf("cdn upload client error HTTP %d: %s", resp.StatusCode, errMsg)
		}
		if resp.StatusCode != http.StatusOK {
			errMsg := resp.Header.Get("x-error-message")
			if errMsg == "" {
				errMsg = fmt.Sprintf("HTTP %d", resp.StatusCode)
			}
			lastErr = fmt.Errorf("cdn upload server error: %s", errMsg)
			continue
		}
		dlParam := strings.TrimSpace(resp.Header.Get("x-encrypted-param"))
		if dlParam == "" {
			lastErr = errors.New("cdn upload response missing x-encrypted-param header")
			continue
		}
		return &UploadedMediaInfo{
			FileKey:                     fileKey,
			DownloadEncryptedQueryParam: dlParam,
			AESKeyHex:                   aesKeyHex,
			PlaintextSize:               rawSize,
			CiphertextSize:              cipherSize,
		}, nil
	}
	if lastErr != nil {
		return nil, fmt.Errorf("cdn upload failed after %d attempts: %w", cdnUploadMaxRetries, lastErr)
	}
	return nil, fmt.Errorf("cdn upload failed after %d attempts", cdnUploadMaxRetries)
}

// downloadCDNMedia downloads bytes from WeChat CDN and decrypts them with AES-128-ECB when an AES key is supplied.
// If overrideHexKey is non-empty (e.g. image_item.aeskey), it takes precedence over media.AESKey.
// If both keys are empty, downloaded bytes are returned as plaintext.
func downloadCDNMedia(
	ctx context.Context,
	client *Client,
	cdnBaseURL string,
	media *CDNMedia,
	overrideHexKey string,
	maxBytes int64,
) ([]byte, error) {
	if media == nil {
		return nil, errors.New("missing CDN media reference")
	}
	dlURL := strings.TrimSpace(media.FullURL)
	if dlURL == "" {
		if strings.TrimSpace(media.EncryptQueryParam) == "" {
			return nil, errors.New("CDN media missing both full_url and encrypt_query_param")
		}
		dlURL = buildCDNDownloadURL(cdnBaseURL, media.EncryptQueryParam)
	}

	var key []byte
	if hexKey := strings.TrimSpace(overrideHexKey); hexKey != "" {
		decoded, err := hex.DecodeString(hexKey)
		if err != nil || len(decoded) != 16 {
			return nil, fmt.Errorf("invalid image hex aeskey")
		}
		key = decoded
	} else if b64Key := strings.TrimSpace(media.AESKey); b64Key != "" {
		parsed, err := parseAESKey(b64Key)
		if err != nil {
			return nil, err
		}
		key = parsed
	}

	if maxBytes <= 0 {
		maxBytes = defaultMaxMediaSize
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.doRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("cdn download HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("cdn media exceeds limit of %d bytes", maxBytes)
	}

	if len(key) == 0 {
		return raw, nil
	}
	return decryptAESECB(raw, key)
}
