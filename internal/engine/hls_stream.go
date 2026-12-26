package engine

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// maxHLSSegmentBytes 是单个 HLS 分片（密文/明文）的大小上限。
const maxHLSSegmentBytes = 64 << 20

func writeAll(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		p = p[n:]
	}
	return nil
}

// streamHLSPlain 把响应体流式写入 w，超过 maxHLSSegmentBytes 立即报错。
func streamHLSPlain(body io.Reader, out io.Writer) (int64, error) {
	limited := &io.LimitedReader{R: body, N: maxHLSSegmentBytes + 1}
	buf := make([]byte, 128<<10)
	var written int64
	for {
		n, rerr := limited.Read(buf)
		if n > 0 {
			if written+int64(n) > maxHLSSegmentBytes {
				return written, fmt.Errorf("HLS segment exceeds %d MiB limit", maxHLSSegmentBytes>>20)
			}
			if werr := writeAll(out, buf[:n]); werr != nil {
				return written, werr
			}
			written += int64(n)
		}
		if rerr == io.EOF {
			return written, nil
		}
		if rerr != nil {
			return written, retryable("%v", rerr)
		}
	}
}

// streamHLSAES128 是找不到 Rust 工具时的兜底：流式 AES-128-CBC 解密。
// 每次只处理约 128KiB 密文，额外只保留 16 字节「最后一块」用于去 PKCS#7 填充。
func streamHLSAES128(body io.Reader, out io.Writer, key, iv []byte) (int64, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return 0, err
	}
	dec := cipher.NewCBCDecrypter(block, iv)
	limited := &io.LimitedReader{R: body, N: maxHLSSegmentBytes + 1}
	buf := make([]byte, 128<<10) // 16 的整数倍
	var pending []byte
	var last [aes.BlockSize]byte
	haveLast := false
	var totalCipher, written int64
	for {
		n, rerr := limited.Read(buf)
		if n > 0 {
			totalCipher += int64(n)
			if totalCipher > maxHLSSegmentBytes {
				return written, fmt.Errorf("HLS segment exceeds %d MiB limit", maxHLSSegmentBytes>>20)
			}
			data := buf[:n]
			if len(pending) > 0 {
				merged := make([]byte, 0, len(pending)+n)
				merged = append(merged, pending...)
				merged = append(merged, data...)
				data = merged
				pending = nil
			}
			usable := len(data) - len(data)%aes.BlockSize
			if usable > 0 {
				chunk := data[:usable]
				dec.CryptBlocks(chunk, chunk)
				if haveLast {
					if werr := writeAll(out, last[:]); werr != nil {
						return written, werr
					}
					written += int64(len(last))
				}
				if usable > aes.BlockSize {
					if werr := writeAll(out, chunk[:usable-aes.BlockSize]); werr != nil {
						return written, werr
					}
					written += int64(usable - aes.BlockSize)
				}
				copy(last[:], chunk[usable-aes.BlockSize:usable])
				haveLast = true
			}
			if usable < len(data) {
				pending = append(pending[:0], data[usable:]...)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return written, retryable("%v", rerr)
		}
	}
	if len(pending) != 0 {
		return written, retryable("AES-128 ciphertext length is not a multiple of 16")
	}
	if !haveLast {
		return written, retryable("AES-128 ciphertext is empty")
	}
	final := last[:]
	if pad := int(last[aes.BlockSize-1]); pad > 0 && pad <= aes.BlockSize {
		final = last[:aes.BlockSize-pad]
	}
	if werr := writeAll(out, final); werr != nil {
		return written, werr
	}
	written += int64(len(final))
	return written, nil
}

// decryptHLSRust 让 Rust 工具以流式 AES-128-CBC 解密 stdin 密文到 dst。
// 密钥/IV 通过环境变量传入，避免出现在命令行参数（ps）里。
func decryptHLSRust(ctx context.Context, tool string, body io.Reader, dst string, key, iv []byte) (int64, error) {
	cmd := exec.CommandContext(ctx, tool, "decrypt", "-", dst)
	cmd.Stdin = body
	cmd.Env = append(os.Environ(),
		"TTS_HLS_KEY="+hex.EncodeToString(key),
		"TTS_HLS_IV="+hex.EncodeToString(iv),
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 600 {
			msg = msg[:600] + "…"
		}
		if msg != "" {
			return 0, retryable("rust decrypt: %v (%s)", err, msg)
		}
		return 0, retryable("rust decrypt: %v", err)
	}
	st, err := os.Stat(dst)
	if err != nil {
		return 0, retryable("rust decrypt: 输出文件无效（%v）", err)
	}
	return st.Size(), nil
}

// decryptHLSToFile 用 Rust 工具优先流式解密到 dst；工具缺失时回退 Go 流式实现。
func (e *Engine) decryptHLSToFile(ctx context.Context, body io.Reader, dst string, keyBytes []byte, key *hlsKey, seq int64) (int64, error) {
	iv := ivForSegment(key, seq)
	if tool := findRustTool(); tool != "" {
		// 每次尝试前清掉旧输出，避免失败后残留半截文件
		_ = os.Remove(dst)
		n, err := decryptHLSRust(ctx, tool, body, dst, keyBytes, iv)
		if err == nil {
			return n, nil
		}
		_ = os.Remove(dst)
		return 0, err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, err
	}
	n, serr := streamHLSAES128(body, out, keyBytes, iv)
	cerr := out.Close()
	if serr == nil {
		serr = cerr
	}
	if serr != nil {
		_ = os.Remove(dst)
		return 0, serr
	}
	return n, nil
}

// hlsSegmentToFile 下载一个 HLS 分片并（如需 AES-128）流式解密到 dst，带重试。
// 返回写入的明文字节数；成功时 dst 完整，失败时会被删除（重试会先清空，避免半截文件）。
// 网络请求仍走 Go 的安全 HTTP 客户端（SSRF 解析 IP 拨号、请求头、Range、代理等），
// 仅把内存密集的流式解密交给 Rust，保持安全边界不变。
func (e *Engine) hlsSegmentToFile(ctx context.Context, opts Options, client *http.Client, keyCache *hlsKeyCache, uri string, key *hlsKey, seq int64, byteRange, dst string) (int64, error) {
	var lastErr error
	for attempt := 0; attempt <= opts.Retries; attempt++ {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		_ = os.Remove(dst)
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
		if rerr != nil {
			return 0, rerr
		}
		applyHeaders(req, opts)
		if byteRange != "" {
			parts := strings.SplitN(byteRange, "@", 2)
			ln, lerr := strconv.ParseInt(parts[0], 10, 64)
			if lerr == nil {
				start := int64(0)
				if len(parts) == 2 {
					if v, perr := strconv.ParseInt(parts[1], 10, 64); perr == nil {
						start = v
					}
				}
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, start+ln-1))
			}
		}
		resp, derr := client.Do(req)
		if derr != nil {
			lastErr = retryable("%v", derr)
		} else if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			lastErr = &httpStatusError{status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
			_ = resp.Body.Close()
		} else {
			reader := newIdleTimeoutReader(resp.Body, DefaultIdleTimeout)
			var n int64
			var serr error
			if key != nil && key.method == "AES-128" {
				kb, kerr := e.hlsKeyBytes(ctx, opts, client, keyCache, key)
				if kerr != nil {
					_ = reader.Close()
					return 0, kerr
				}
				n, serr = e.decryptHLSToFile(ctx, reader, dst, kb, key, seq)
			} else {
				out, oerr := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
				if oerr != nil {
					_ = reader.Close()
					return 0, oerr
				}
				n, serr = streamHLSPlain(reader, out)
				cerr := out.Close()
				if serr == nil {
					serr = cerr
				}
				if serr != nil {
					_ = os.Remove(dst)
				}
			}
			_ = reader.Close()
			if serr != nil {
				lastErr = serr
			} else {
				return n, nil
			}
		}
		if !isRetryable(lastErr) {
			return 0, lastErr
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(backoff(attempt)):
		}
	}
	return 0, lastErr
}
