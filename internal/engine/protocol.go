package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
)

// Protocol 是下载协议的名字（小写）。
type Protocol string

const (
	ProtocolHTTP     Protocol = "http"
	ProtocolHTTPS    Protocol = "https"
	ProtocolFTP      Protocol = "ftp"
	ProtocolFTPS     Protocol = "ftps"
	ProtocolSFTP     Protocol = "sftp"
	ProtocolTorrent  Protocol = "torrent"
	ProtocolMagnet   Protocol = "magnet"
	ProtocolMetalink Protocol = "metalink"
	ProtocolED2K     Protocol = "ed2k"
	ProtocolHLS      Protocol = "hls"
	ProtocolDASH     Protocol = "dash"
	ProtocolFile     Protocol = "file"
)

// ProtocolStatus 描述协议的支持状态（给 CLI / 插件展示）。
type ProtocolStatus struct {
	Protocol    Protocol `json:"protocol"`
	Implemented bool     `json:"implemented"`
	Note        string   `json:"note,omitempty"`
}

// protocolCatalog 是「计划支持/已支持」的协议清单（M1 只实现了 HTTP(S)，其余是预留位）。
var protocolCatalog = []ProtocolStatus{
	{ProtocolHTTP, true, "HTTP/1.1 + HTTP/2 + HTTP/3（h3 可选，QUIC；分片、续传、限速、校验）"},
	{ProtocolHTTPS, true, "同 HTTP"},
	{ProtocolFTP, true, "FTP（单连接 + REST 续传，支持目录树/递归）"},
	{ProtocolFTPS, true, "FTPES / FTP over explicit TLS（AUTH TLS + PROT P 控制与数据加密）"},
	{ProtocolSFTP, true, "SFTP（ssh 密码或 ?key= 私钥）"},
	{ProtocolMetalink, true, "Metalink 4（.meta4：镜像 + 校验）"},
	{ProtocolHLS, true, "HLS VOD（m3u8，AES-128，分片并发+拼接）"},
	{ProtocolDASH, true, "DASH VOD（mpd，SegmentTemplate/SegmentList）"},
	{ProtocolTorrent, true, "BitTorrent .torrent（anacrolix/torrent）"},
	{ProtocolMagnet, true, "magnet 链接（DHT/tracker）"},
	{ProtocolED2K, true, "ED2K（goed2k / eMule 网络：server + KAD）"},
	{ProtocolFile, false, "本地文件暂不处理"},
}

// Protocols 返回所有协议支持状态（含已注册扩展声明的 scheme）。
func Protocols() []ProtocolStatus {
	out := make([]ProtocolStatus, len(protocolCatalog))
	copy(out, protocolCatalog)
	for _, ext := range ListExtensions() {
		for _, scheme := range ext.Schemes {
			out = append(out, ProtocolStatus{Protocol: Protocol(scheme), Implemented: true, Note: "extension: " + ext.Name})
		}
	}
	return out
}

// DetectProtocol 根据 URL 的 scheme/前缀/扩展名推断协议。
// 这是给后续协议（FTP/SFTP/BT/HLS/DASH/Metalink/ED2K）预留的统一入口：
// 下载前先 Detect → 再分派给对应 Prober。
func DetectProtocol(raw string) Protocol {
	trimmed := strings.TrimSpace(raw)
	lower := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(lower, "magnet:"):
		return ProtocolMagnet
	case strings.HasPrefix(lower, "ed2k://"):
		return ProtocolED2K
	case strings.HasPrefix(lower, "file://"):
		return ProtocolFile
	}
	if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" {
		switch strings.ToLower(u.Scheme) {
		case "http", "https":
			proto := ProtocolHTTP
			if strings.ToLower(u.Scheme) == "https" {
				proto = ProtocolHTTPS
			}
			// 以 .m3u8/.mpd/.torrent/.meta4 结尾的 URL 交给对应协议的探测（之后可回退 HTTP）
			pathOnly := strings.ToLower(u.Path)
			switch {
			case strings.HasSuffix(pathOnly, ".m3u8"):
				return ProtocolHLS
			case strings.HasSuffix(pathOnly, ".mpd"):
				return ProtocolDASH
			case strings.HasSuffix(pathOnly, ".torrent"):
				return ProtocolTorrent
			case strings.HasSuffix(pathOnly, ".meta4"), strings.HasSuffix(pathOnly, ".metalink"):
				return ProtocolMetalink
			}
			return proto
		case "ftp":
			return ProtocolFTP
		case "ftps", "ftpes":
			// FTPES = FTP over explicit TLS（AUTH TLS），统一按显式 FTPS 处理
			return ProtocolFTPS
		case "sftp":
			return ProtocolSFTP
		}
	}
	// 无 scheme：按扩展名猜
	base := strings.ToLower(trimmed)
	if i := strings.IndexAny(base, "?#"); i >= 0 {
		base = base[:i]
	}
	switch {
	case strings.HasSuffix(base, ".torrent"):
		return ProtocolTorrent
	case strings.HasSuffix(base, ".m3u8"):
		return ProtocolHLS
	case strings.HasSuffix(base, ".mpd"):
		return ProtocolDASH
	case strings.HasSuffix(base, ".meta4"), strings.HasSuffix(base, ".metalink"):
		return ProtocolMetalink
	}
	return ""
}

// UnsupportedProtocolError 表示识别出了协议但内核还没实现它。
type UnsupportedProtocolError struct {
	Protocol Protocol
}

func (e *UnsupportedProtocolError) Error() string {
	return fmt.Sprintf("protocol %q is recognised but not implemented yet", e.Protocol)
}

// ProbeURL 按协议分派探测；M1 只有 http/https 走真探测，其它协议返回 UnsupportedProtocolError。
// 后续新增协议时在 switch 里加分支并填 Resource 即可，调用方（download）不用改。
func (e *Engine) ProbeURL(ctx context.Context, rawURL string, opts Options, client *http.Client) (*probeInfo, error) {
	switch proto := DetectProtocol(rawURL); proto {
	case ProtocolHTTP, ProtocolHTTPS:
		return e.probe(ctx, rawURL, opts, client)
	case "":
		return nil, fmt.Errorf("cannot detect protocol for %q", rawURL)
	case ProtocolTorrent, ProtocolMagnet:
		return &probeInfo{FileName: nameFromURL(rawURL)}, nil
	case ProtocolHLS, ProtocolDASH:
		u, uerr := url.Parse(rawURL)
		nm := ""
		if uerr == nil {
			nm = path.Base(u.Path)
		}
		return &probeInfo{FileName: nm}, nil
	case ProtocolFTP, ProtocolFTPS, ProtocolSFTP:
		// 元数据探测走各自的连接器（downloadFTP/downloadSFTP），这里只给出文件名
		u, uerr := url.Parse(rawURL)
		name := ""
		if uerr == nil {
			name = path.Base(u.Path)
		}
		return &probeInfo{Total: 0, SupportsRange: false, FileName: name}, nil
	case ProtocolMetalink:
		u, uerr := url.Parse(rawURL)
		name := ""
		if uerr == nil {
			name = path.Base(u.Path)
		}
		return &probeInfo{FileName: name}, nil
	case ProtocolED2K:
		return &probeInfo{FileName: ed2kLinkName(rawURL)}, nil
	default:
		return nil, &UnsupportedProtocolError{Protocol: proto}
	}
}

// ProbeSummary 是给 MCP 等外部接口用的导出探测摘要（probeInfo 本身不导出）。
type ProbeSummary struct {
	Protocol      Protocol `json:"protocol"`
	HTTPProto     string   `json:"httpProto,omitempty"` // 实际使用的 HTTP 协议：h1/h2/h3
	Total         int64    `json:"total"`
	SupportsRange bool     `json:"supportsRange"`
	ETag          string   `json:"etag,omitempty"`
	LastModified  string   `json:"lastModified,omitempty"`
	FileName      string   `json:"fileName,omitempty"`
	ContentType   string   `json:"contentType,omitempty"`
	IsHTML        bool     `json:"isHTML,omitempty"`
}

// ProbeSummary 探测 URL（HTTP 大小/Range/ETag/文件名/是否 HTML；其它协议返回协议与文件名）。
func (e *Engine) ProbeSummary(ctx context.Context, rawURL string, opts Options) (*ProbeSummary, error) {
	info, err := e.ProbeURLWithOptions(ctx, rawURL, opts)
	if err != nil {
		return nil, err
	}
	out := &ProbeSummary{Protocol: DetectProtocol(rawURL)}
	if info != nil {
		out.HTTPProto = info.HTTPProto
		out.Total, out.SupportsRange, out.ETag, out.LastModified = info.Total, info.SupportsRange, info.ETag, info.LastModified
		out.FileName, out.ContentType, out.IsHTML = info.FileName, info.ContentType, info.IsHTML
	}
	return out, nil
}

// ProbeURLWithOptions 是给 CLI（detect）用的便捷探测：内部创建 client 并调用 ProbeURL。
func (e *Engine) ProbeURLWithOptions(ctx context.Context, rawURL string, opts Options) (*probeInfo, error) {
	if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil && u.Host != "" {
		// 顶层探测时也记录 origin：回环源允许回环，公网源后续重定向/子请求到内网会被 SSRF 拦截
		opts.originHost = u.Host
		opts.originScheme = strings.ToLower(u.Scheme)
	}
	return e.ProbeURL(ctx, rawURL, opts, e.clientFor(opts))
}

// ed2kLinkName 从 ed2k://|file|<name>|<size>|<hash>|/ 里取文件名。
func ed2kLinkName(raw string) string {
	body := strings.TrimPrefix(strings.TrimSpace(raw), "ed2k://")
	parts := strings.Split(body, "|")
	for i := 0; i+1 < len(parts); i++ {
		if strings.EqualFold(parts[i], "file") {
			return sanitizeName(parts[i+1])
		}
	}
	return ""
}

// ed2kRawLinkName 取 ed2k 链接里未清洗的文件名（用于校验是否安全）。
func ed2kRawLinkName(raw string) string {
	body := strings.TrimPrefix(strings.TrimSpace(raw), "ed2k://")
	parts := strings.Split(body, "|")
	for i := 0; i+1 < len(parts); i++ {
		if strings.EqualFold(parts[i], "file") {
			return parts[i+1]
		}
	}
	return ""
}
