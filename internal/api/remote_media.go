package api

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"path"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"golang.org/x/sync/errgroup"
)

const remoteMediaUserAgent = "AIStudio2API (+https://github.com/Mag1cFall/AIStudio2API)"

var remoteMediaValidator = outboundValidator{
	kind:             "remote_media",
	requireAllowlist: false,
	allowRedirects:   true,
	maxRedirects:     10,
	envProxy:         true,
}

// remoteMediaClient 是下载外部媒体的 HTTP 客户端，每次请求、重定向与底层建连均校验公网地址与协议
var remoteMediaClient = newRemoteMediaClient()

func newRemoteMediaClient() *http.Client {
	client, err := remoteMediaValidator.newHTTPClient(0, nil)
	if err != nil {
		panic(err)
	}
	return client
}


// remoteMediaConcurrency 是一次请求同时下载的外部媒体 URL 数上限
const remoteMediaConcurrency = 4

func (s *server) closeRemoteMediaClient() {
	if s == nil {
		return
	}
	s.remoteMediaMu.Lock()
	tr := s.remoteMediaTransport
	s.remoteMediaProxy = ""
	s.remoteMediaAllowlist = ""
	s.remoteMediaClient = nil
	s.remoteMediaTransport = nil
	s.remoteMediaMu.Unlock()
	if tr != nil {
		tr.CloseIdleConnections()
	}
}

func isRemoteMediaDisabled(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return strings.EqualFold(trimmed, "none") || strings.EqualFold(trimmed, "off")
}

func (s *server) remoteMediaValidatorFor(proxyRaw, allowRaw string) outboundValidator {
	v := remoteMediaValidator
	if allowRaw != "" {
		v.configKey = "allowed_media_hosts"
		v.allowlist = ParseOutboundAllowlist(allowRaw)
		v.requireAllowlist = true
	}
	if proxyRaw != "" {
		p := proxyRaw
		v.egressProxy = func() string { return p }
		v.envProxy = false
	}
	return v
}

func (s *server) remoteMediaClientForRequest() (*http.Client, outboundValidator, func(), error) {
	var proxyRaw, allowRaw string
	if s != nil {
		if s.config.EgressProxy != nil {
			proxyRaw = strings.TrimSpace(s.config.EgressProxy())
		}
		if s.config.AllowedMediaHosts != nil {
			allowRaw = strings.TrimSpace(s.config.AllowedMediaHosts())
		}
	}
	if isRemoteMediaDisabled(allowRaw) {
		return nil, outboundValidator{}, nil, fmt.Errorf("%w: remote_media outbound downloads are disabled by allowed_media_hosts", errOutboundBlocked)
	}
	if s != nil && (proxyRaw != "" || allowRaw != "") {
		v := s.remoteMediaValidatorFor(proxyRaw, allowRaw)
		s.remoteMediaMu.Lock()
		if s.remoteMediaClient != nil && s.remoteMediaProxy == proxyRaw && s.remoteMediaAllowlist == allowRaw {
			client := s.remoteMediaClient
			s.remoteMediaMu.Unlock()
			return client, v, func() {}, nil
		}
		s.remoteMediaMu.Unlock()

		tr, err := v.newTransport()
		if err != nil {
			return nil, outboundValidator{}, nil, err
		}
		client := v.newHTTPClientWithTransport(0, tr, nil)

		var oldTransport *http.Transport
		s.remoteMediaMu.Lock()
		if s.config.Lifecycle != nil && s.config.Lifecycle.Err() != nil {
			s.remoteMediaMu.Unlock()
			return client, v, tr.CloseIdleConnections, nil
		}
		if s.remoteMediaClient != nil && s.remoteMediaProxy == proxyRaw && s.remoteMediaAllowlist == allowRaw {
			existing := s.remoteMediaClient
			s.remoteMediaMu.Unlock()
			tr.CloseIdleConnections()
			return existing, v, func() {}, nil
		}
		oldTransport = s.remoteMediaTransport
		s.remoteMediaProxy = proxyRaw
		s.remoteMediaAllowlist = allowRaw
		s.remoteMediaClient = client
		s.remoteMediaTransport = tr
		s.remoteMediaMu.Unlock()
		if oldTransport != nil {
			oldTransport.CloseIdleConnections()
		}
		return client, v, func() {}, nil
	}
	if s != nil {
		s.closeRemoteMediaClient()
	}
	return remoteMediaClient, remoteMediaValidator, func() {}, nil
}

// inlineRemoteMedia 将内容中的 http(s) 文件引用并发下载并替换为内联媒体
// 同一 URL 去重只下载一次，不同 URL 并发上限为 remoteMediaConcurrency，任一失败即取消其余下载
// Gemini Files API 的文件 URI 保持原样不下载
func (s *server) inlineRemoteMedia(ctx context.Context, contents []aistudio.Content) error {
	return inlineRemoteMediaWithClient(ctx, contents, s)
}

func inlineRemoteMedia(ctx context.Context, contents []aistudio.Content) error {
	return inlineRemoteMediaWithClient(ctx, contents, nil)
}

func inlineRemoteMediaWithClient(ctx context.Context, contents []aistudio.Content, s *server) error {
	var parts []*aistudio.Part
	// first 是每个 URL 第一次出现的片段，下载时取它声明的 MIME
	var first []*aistudio.Part
	var index map[string]int
	for contentIndex := range contents {
		for partIndex := range contents[contentIndex].Parts {
			part := &contents[contentIndex].Parts[partIndex]
			if part.File == nil || !remoteMediaURL(part.File.ID) || geminiFilesAPIURI(part.File.ID) {
				continue
			}
			parts = append(parts, part)
			if index == nil {
				index = make(map[string]int)
			}
			if _, ok := index[part.File.ID]; !ok {
				index[part.File.ID] = len(first)
				first = append(first, part)
			}
		}
	}
	if len(first) == 0 {
		return nil
	}
	client, validator, cleanup, err := s.remoteMediaClientForRequest()
	if err != nil {
		return err
	}
	defer cleanup()
	blobs := make([]*aistudio.Blob, len(first))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(remoteMediaConcurrency)
	for i, part := range first {
		rawURL, declared := part.File.ID, part.File.MIME
		group.Go(func() error {
			var err error
			if blobs[i], err = downloadRemoteMediaWithValidator(groupCtx, client, validator, rawURL, declared); err != nil {
				return fmt.Errorf("Error while downloading %s: %w", rawURL, err)
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	for _, part := range parts {
		blob := blobs[index[part.File.ID]]
		part.DisplayName = cmp.Or(part.DisplayName, part.File.Name)
		part.File, part.InlineData = nil, blob
	}
	return nil
}

func remoteMediaURL(value string) bool {
	lower := strings.ToLower(value)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

// checkRemoteMediaHost 拒绝解析到本机、私网、链路本地、CGNAT、组播、未指定或保留地址的主机
func checkRemoteMediaHost(ctx context.Context, host string) error {
	_, err := remoteMediaValidator.resolveAndCheckHost(ctx, host)
	return err
}

// checkRemoteMediaAddress 拒绝全部非公网 IP 地址
func checkRemoteMediaAddress(address netip.Addr) error {
	return CheckPublicIP(address)
}

// downloadRemoteMedia 下载外部媒体并规范化图片负载，单文件大小上限为 openAIFileMaxBytes
// MIME 优先取非八位字节流的响应 Content-Type，其次按声明值、URL 文件名与内容嗅探判定
func downloadRemoteMedia(ctx context.Context, rawURL string, declared string) (*aistudio.Blob, error) {
	return downloadRemoteMediaWithValidator(ctx, remoteMediaClient, remoteMediaValidator, rawURL, declared)
}

func downloadRemoteMediaWithClient(ctx context.Context, client *http.Client, rawURL string, declared string) (*aistudio.Blob, error) {
	return downloadRemoteMediaWithValidator(ctx, client, remoteMediaValidator, rawURL, declared)
}

func downloadRemoteMediaWithValidator(ctx context.Context, client *http.Client, validator outboundValidator, rawURL string, declared string) (*aistudio.Blob, error) {
	if _, err := validator.validateURLPolicy(rawURL); err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", remoteMediaUserAgent)
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("HTTP %s", response.Status)
	}
	if response.ContentLength > openAIFileMaxBytes {
		return nil, fmt.Errorf("content exceeds %d bytes", openAIFileMaxBytes)
	}
	buffer := bytes.NewBuffer(make([]byte, 0, max(response.ContentLength, 0)+bytes.MinRead))
	if _, err := buffer.ReadFrom(io.LimitReader(response.Body, openAIFileMaxBytes+1)); err != nil {
		return nil, err
	}
	data := buffer.Bytes()
	if int64(len(data)) > openAIFileMaxBytes {
		return nil, fmt.Errorf("content exceeds %d bytes", openAIFileMaxBytes)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("response body is empty")
	}
	mimeType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || mimeType == "application/octet-stream" || mimeType == "binary/octet-stream" {
		mimeType = declared
	}
	mimeType, data = normalizeImagePayload(attachmentMIME(mimeType, path.Base(response.Request.URL.Path), data), data)
	return &aistudio.Blob{MIME: mimeType, Data: data}, nil
}
