package api

import (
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
	s.remoteMediaClient = nil
	s.remoteMediaTransport = nil
	s.remoteMediaMu.Unlock()
	if tr != nil {
		tr.CloseIdleConnections()
	}
}

func (s *server) remoteMediaClientForRequest() (*http.Client, func(), error) {
	if s != nil && s.config.EgressProxy != nil {
		proxyRaw := strings.TrimSpace(s.config.EgressProxy())
		if proxyRaw != "" {
			s.remoteMediaMu.Lock()
			if s.remoteMediaClient != nil && s.remoteMediaProxy == proxyRaw {
				client := s.remoteMediaClient
				s.remoteMediaMu.Unlock()
				return client, func() {}, nil
			}
			s.remoteMediaMu.Unlock()

			v := remoteMediaValidator
			v.egressProxy = func() string { return proxyRaw }
			v.envProxy = false
			tr, err := v.newTransport()
			if err != nil {
				return nil, nil, err
			}
			client := v.newHTTPClientWithTransport(0, tr, nil)

			var oldTransport *http.Transport
			s.remoteMediaMu.Lock()
			if s.config.Lifecycle != nil && s.config.Lifecycle.Err() != nil {
				s.remoteMediaMu.Unlock()
				return client, tr.CloseIdleConnections, nil
			}
			if s.remoteMediaClient != nil && s.remoteMediaProxy == proxyRaw {
				existing := s.remoteMediaClient
				s.remoteMediaMu.Unlock()
				tr.CloseIdleConnections()
				return existing, func() {}, nil
			}
			oldTransport = s.remoteMediaTransport
			s.remoteMediaProxy = proxyRaw
			s.remoteMediaClient = client
			s.remoteMediaTransport = tr
			s.remoteMediaMu.Unlock()
			if oldTransport != nil {
				oldTransport.CloseIdleConnections()
			}
			return client, func() {}, nil
		}
		s.closeRemoteMediaClient()
	}
	return remoteMediaClient, func() {}, nil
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
	client, cleanup, err := s.remoteMediaClientForRequest()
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
			if blobs[i], err = downloadRemoteMediaWithClient(groupCtx, client, rawURL, declared); err != nil {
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
	return downloadRemoteMediaWithClient(ctx, remoteMediaClient, rawURL, declared)
}

func downloadRemoteMediaWithClient(ctx context.Context, client *http.Client, rawURL string, declared string) (*aistudio.Blob, error) {
	if _, err := remoteMediaValidator.validateURLPolicy(rawURL); err != nil {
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
	data, err := io.ReadAll(io.LimitReader(response.Body, openAIFileMaxBytes+1))
	if err != nil {
		return nil, err
	}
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
