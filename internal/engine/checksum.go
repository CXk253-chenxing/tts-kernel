package engine

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"os"
	"strings"
)

// checksumSpec 是解析后的校验要求（算法 + 小写 hex）。
type checksumSpec struct {
	algo  string
	value string
}

// parseChecksum 接受：裸 hex（按长度推断 md5/sha1/sha256/sha512）、`algo:hex`、SRI `algo-base64`。
func parseChecksum(raw string) (*checksumSpec, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	// SRI: sha256-BASE64
	if i := strings.IndexByte(s, '-'); i > 0 {
		algo := strings.ToLower(s[:i])
		switch algo {
		case "md5", "sha1", "sha256", "sha512":
			if b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s[i+1:])); err == nil {
				return &checksumSpec{algo: algo, value: hex.EncodeToString(b)}, nil
			}
		}
	}
	algo := ""
	val := s
	if i := strings.IndexByte(s, ':'); i > 0 {
		algo = strings.ToLower(strings.TrimSpace(s[:i]))
		val = s[i+1:]
	}
	val = strings.ToLower(strings.TrimSpace(val))
	if algo == "" {
		switch len(val) {
		case 32:
			algo = "md5"
		case 40:
			algo = "sha1"
		case 64:
			algo = "sha256"
		case 128:
			algo = "sha512"
		default:
			return nil, fmt.Errorf("cannot infer checksum algorithm from %q", raw)
		}
	}
	if _, ok := newHasher(algo); !ok {
		return nil, fmt.Errorf("unsupported checksum algorithm %q", algo)
	}
	if _, err := hex.DecodeString(val); err != nil {
		return nil, fmt.Errorf("invalid checksum value (not hex): %q", raw)
	}
	return &checksumSpec{algo: algo, value: val}, nil
}

func newHasher(algo string) (hash.Hash, bool) {
	switch algo {
	case "md5":
		return md5.New(), true
	case "sha1":
		return sha1.New(), true
	case "sha256":
		return sha256.New(), true
	case "sha512":
		return sha512.New(), true
	}
	return nil, false
}

func hashFileAlgo(path, algo string) (string, error) {
	h, ok := newHasher(algo)
	if !ok {
		return "", fmt.Errorf("unsupported checksum algorithm %q", algo)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	// 1MiB 读缓冲：大文件校验减少 read 系统调用（哈希本身仍是顺序 CPU 计算）。
	buf := make([]byte, 1<<20)
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// VerifyResult 是本地文件校验结果（给 MCP verify 工具用）。
type VerifyResult struct {
	Algorithm string `json:"algorithm"`
	Expected  string `json:"expected"`
	Actual    string `json:"actual"`
	OK        bool   `json:"ok"`
}

// VerifyFile 按 checksum（裸 hex / algo:hex / SRI）校验本地文件，返回算法/期望/实际值。
func VerifyFile(path, checksum string) (*VerifyResult, error) {
	spec, err := parseChecksum(checksum)
	if err != nil {
		return nil, err
	}
	if spec == nil {
		return nil, fmt.Errorf("checksum is required")
	}
	actual, err := hashFileAlgo(path, spec.algo)
	if err != nil {
		return nil, err
	}
	return &VerifyResult{Algorithm: spec.algo, Expected: spec.value, Actual: actual, OK: strings.EqualFold(actual, spec.value)}, nil
}

// verifyChecksum 校验文件；(spec 为 nil 表示不需要校验)。
func verifyChecksum(path string, spec *checksumSpec) error {
	if spec == nil {
		return nil
	}
	got, err := hashFileAlgo(path, spec.algo)
	if err != nil {
		return err
	}
	if !strings.EqualFold(got, spec.value) {
		return fmt.Errorf("%s mismatch: got %s want %s", spec.algo, got, spec.value)
	}
	return nil
}
