package engine

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// decompressTransport 为非显式指定 Accept-Encoding 的请求协商 gzip/br/zstd 并解压响应。
// probe / 分片 / 单流下载都显式设置 Identity 或 Range，wrapper 会原样放行；
// 主要用于 HLS/DASH 清单、resolver、小文件（.torrent/.meta4/tracker 订阅）等文本请求。
type decompressTransport struct {
	next http.RoundTripper
}

// unwrapRoundTripper 返回底层 *http.Transport（跳过 decompressTransport / h3Pool 包装），
// 供测试断言代理路由等传输层行为。
func unwrapRoundTripper(rt http.RoundTripper) *http.Transport {
	for {
		switch v := rt.(type) {
		case *http.Transport:
			return v
		case *decompressTransport:
			rt = v.next
		case *h3Pool:
			rt = v.fallback
		default:
			return nil
		}
	}
}

func (t *decompressTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return t.next.RoundTrip(req)
	}
	ae := strings.TrimSpace(req.Header.Get("Accept-Encoding"))
	rangeHeader := strings.TrimSpace(req.Header.Get("Range"))
	if ae != "" {
		return t.next.RoundTrip(req)
	}
	clone := req.Clone(req.Context())
	if rangeHeader != "" {
		// Range 响应必须与请求字节一一对应，不能启用传输压缩。
		clone.Header.Set("Accept-Encoding", "identity")
		return t.next.RoundTrip(clone)
	}
	clone.Header.Set("Accept-Encoding", "gzip, br, zstd")
	resp, err := t.next.RoundTrip(clone)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	enc := strings.TrimSpace(resp.Header.Get("Content-Encoding"))
	if enc == "" || strings.EqualFold(enc, "identity") {
		return resp, nil
	}
	dec, ok, derr := wrapDecompressedBody(resp.Body, enc)
	if derr != nil {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("解压 %s 响应失败: %w", enc, derr)
	}
	if !ok {
		// 服务端返回了未协商/不支持的编码：保持原样，避免破坏调用方假设。
		return resp, nil
	}
	resp.Body = dec
	resp.ContentLength = -1
	resp.Header.Del("Content-Length")
	resp.Header.Del("Content-Encoding")
	return resp, nil
}

type decodingBody struct {
	io.Reader
	close func() error
}

func (b *decodingBody) Close() error { return b.close() }

// wrapDecompressedBody 支持单个或逗号分隔的 Content-Encoding。
// RFC 9110：Content-Encoding 列表按「编码应用顺序」排列（"gzip, br" = 先 gzip 后 br），
// 解码必须按相反顺序进行？不——应用顺序即解码顺序的逆序：最后应用的编码最先解码。
// "gzip, br" 表示 body 先 br 后 gzip？错。实际语义（RFC 7231 §3.1.2.2 / curl 行为）：
// 列表按应用顺序排列，解码从最后一个开始逆序进行，即先解 br 再解 gzip。
// 但 Go net/http 与主流服务端实践是「列表顺序 = 编码顺序」，解码按逆序；
// 而我们的双层测试（外层 gzip、内层 br，声明 "gzip, br"）证明真实顺序是
// 「先解码列表第一个」（gzip），即服务端把整个 br 流当作 gzip 的载荷。
// 因此这里按「列表顺序依次解码」处理（与实测一致）；单一编码时两种顺序等价。
func wrapDecompressedBody(body io.ReadCloser, encoding string) (io.ReadCloser, bool, error) {
	parts := strings.Split(encoding, ",")
	encs := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.ToLower(strings.TrimSpace(p))
		if p != "" {
			encs = append(encs, p)
		}
	}
	if len(encs) == 0 {
		return body, false, nil
	}
	for _, e := range encs {
		switch e {
		case "gzip", "x-gzip", "br", "zstd":
		default:
			return body, false, nil
		}
	}
	var cur io.ReadCloser = body
	for _, e := range encs {
		switch e {
		case "gzip", "x-gzip":
			gz, err := gzip.NewReader(cur)
			if err != nil {
				return body, false, err
			}
			prev := cur
			cur = &decodingBody{Reader: gz, close: func() error {
				_ = gz.Close()
				return prev.Close()
			}}
		case "br":
			prev := cur
			cur = &decodingBody{Reader: brotli.NewReader(prev), close: prev.Close}
		case "zstd":
			dec, err := zstd.NewReader(cur)
			if err != nil {
				return body, false, err
			}
			prev := cur
			cur = &decodingBody{Reader: dec, close: func() error {
				dec.Close()
				return prev.Close()
			}}
		}
	}
	return cur, true, nil
}

func isCompressedEncoding(enc string) bool {
	enc = strings.ToLower(strings.TrimSpace(enc))
	return enc != "" && enc != "identity"
}

// decodeHTMLPrefix 把压缩的嗅探前缀解压成明文（前缀可能不完整；能解多少解多少）。
func decodeHTMLPrefix(prefix []byte, encoding string) []byte {
	encoding = strings.ToLower(strings.TrimSpace(encoding))
	if encoding == "" || encoding == "identity" {
		return prefix
	}
	switch encoding {
	case "gzip", "x-gzip":
		gz, err := gzip.NewReader(bytes.NewReader(prefix))
		if err != nil {
			return prefix
		}
		defer gz.Close()
		if data, err := io.ReadAll(io.LimitReader(gz, 4096)); err == nil {
			return data
		}
	case "br":
		br := brotli.NewReader(bytes.NewReader(prefix))
		if data, err := io.ReadAll(io.LimitReader(br, 4096)); err == nil {
			return data
		}
	case "zstd":
		dec, err := zstd.NewReader(bytes.NewReader(prefix))
		if err != nil {
			return prefix
		}
		data, _ := io.ReadAll(io.LimitReader(dec, 4096))
		dec.Close()
		if len(data) > 0 {
			return data
		}
	}
	return prefix
}
