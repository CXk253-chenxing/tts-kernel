package engine

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/bodgit/sevenzip"
	"github.com/nwaples/rardecode/v2"
	"github.com/ulikunitz/xz"
)

const (
	maxExtractEntries         = 20000
	maxExtractFileSize  int64 = 4 << 30 // 单文件最大 4GB
	maxExtractTotalSize int64 = 8 << 30 // 总解压大小最大 8GB
	postScriptTimeout         = 5 * time.Minute
	webhookTimeout            = 15 * time.Second
	maxScriptOutput           = 16 * 1024
)

// PostContext 是下载后脚本的上下文信息。
type PostContext struct {
	TaskID       string
	Path         string
	Name         string
	Dir          string
	URL          string
	ExtractedDir string
	Status       string
}

// ClassifyCategory 按扩展名（大小写不敏感）返回分类目录名。
func ClassifyCategory(name string) string {
	base := strings.ToLower(filepath.Base(name))
	ext := ""
	if i := strings.LastIndexByte(base, '.'); i >= 0 {
		ext = base[i+1:]
	}
	switch ext {
	case "jpg", "jpeg", "png", "gif", "webp", "svg", "bmp", "ico", "heic", "avif", "tiff":
		return "Images"
	case "mp4", "mkv", "avi", "mov", "webm", "flv", "wmv", "m4v", "ts", "m2ts":
		return "Videos"
	case "mp3", "flac", "wav", "ogg", "m4a", "aac", "opus", "wma":
		return "Music"
	case "zip", "7z", "rar", "tar", "gz", "tgz", "bz2", "xz", "zst", "iso":
		return "Archives"
	case "pdf", "doc", "docx", "xls", "xlsx", "ppt", "pptx", "txt", "md", "csv", "epub":
		return "Documents"
	case "apk", "exe", "msi", "dmg", "deb", "rpm", "jar", "appimage", "bin":
		return "Software"
	default:
		return "Other"
	}
}

// safeCategoryName 校验分类名是否为合法纯目录名（拒绝 ..、路径分隔符等）。
func safeCategoryName(category string) (string, error) {
	cat := strings.TrimSpace(category)
	if cat == "" || cat == "." || cat == ".." {
		return "", fmt.Errorf("非法分类名 %q", category)
	}
	if strings.ContainsAny(cat, `/\`) || filepath.IsAbs(cat) || filepath.VolumeName(cat) != "" {
		return "", fmt.Errorf("分类名不能包含路径分隔符: %q", category)
	}
	s := sanitizeName(cat)
	if s == "" || s == "." || s == ".." {
		return "", fmt.Errorf("分类名不合法: %q", category)
	}
	return s, nil
}

// ApplyCategoryDir 根据 category / autoClassify 计算分类子目录。
func ApplyCategoryDir(dir, category string, autoClassify bool, filename string) (string, error) {
	if strings.TrimSpace(category) != "" {
		cat, err := safeCategoryName(category)
		if err != nil {
			return "", err
		}
		return filepath.Join(dir, cat), nil
	}
	if autoClassify {
		return filepath.Join(dir, ClassifyCategory(filename)), nil
	}
	return dir, nil
}

// archiveExtAndBase 识别支持的压缩格式并返回去掉完整压缩后缀的基础文件名（如 foo.tar.gz -> foo）。
func archiveExtAndBase(name string) (ext, base string, ok bool) {
	lower := strings.ToLower(name)
	for _, e := range []string{".tar.gz", ".tar.bz2", ".tar.xz", ".tar", ".tgz", ".zip", ".7z", ".rar", ".gz"} {
		if strings.HasSuffix(lower, e) {
			return e, name[:len(name)-len(e)], true
		}
	}
	return "", name, false
}

// isArchiveName 判断文件名是否为支持的自动解压格式。
func isArchiveName(name string) bool {
	_, _, ok := archiveExtAndBase(name)
	return ok
}

// safeExtractTarget 校验归档内条目名，返回 destDir 下的安全目标绝对路径。
func safeExtractTarget(destDir, entryName string) (string, error) {
	if entryName == "" {
		return "", errors.New("空条目名")
	}
	if strings.ContainsRune(entryName, 0) {
		return "", fmt.Errorf("条目名包含 NUL 字符: %q", entryName)
	}
	// 统一正斜杠处理，兼容 Unix/Windows 风格归档路径。
	norm := strings.ReplaceAll(entryName, "\\", "/")
	if strings.HasPrefix(norm, "/") || path.IsAbs(norm) {
		return "", fmt.Errorf("拒绝绝对路径条目: %q", entryName)
	}
	// 盘符检查（C:、C:/... 等）或任何段含冒号盘符形式
	if len(norm) >= 2 && norm[1] == ':' && ((norm[0] >= 'A' && norm[0] <= 'Z') || (norm[0] >= 'a' && norm[0] <= 'z')) {
		return "", fmt.Errorf("拒绝盘符路径条目: %q", entryName)
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", fmt.Errorf("拒绝路径穿越条目: %q", entryName)
		}
	}
	clean := filepath.Clean(filepath.FromSlash(norm))
	if filepath.IsAbs(clean) || clean == "." {
		if clean == "." {
			return filepath.Clean(destDir), nil
		}
		return "", fmt.Errorf("非法条目路径: %q", entryName)
	}
	destAbs, err := filepath.Abs(destDir)
	if err != nil {
		return "", err
	}
	target := filepath.Join(destAbs, clean)
	rel, err := filepath.Rel(destAbs, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("条目路径逃逸目标目录: %q", entryName)
	}
	return target, nil
}

// writeLimitedFile 将 r 的内容写入 target（权限 0644），限制单文件和累计总字节数。
// destRoot 是解压根目录：target 必须在其内，且沿途已存在的目录不能是符号链接。
// 只有「本次新建」的文件才记入 written（失败清理时不会误删预先存在的同名文件）。
func writeLimitedFile(destRoot, target string, r io.Reader, budget *int64, written *[]string) error {
	if err := checkNoSymlinkChain(destRoot, target); err != nil {
		return err
	}
	existed := false
	if fi, err := os.Lstat(target); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("拒绝覆盖符号链接: %s", target)
		}
		if fi.IsDir() {
			return fmt.Errorf("目标路径已是目录: %s", target)
		}
		existed = true
	}
	if existed {
		// 不覆盖预先存在的文件：归档内容可能覆盖用户原有文件（数据丢失 / 配置投毒）
		return fmt.Errorf("目标文件已存在，拒绝覆盖: %s", target)
	}
	*written = append(*written, target)
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := copyWithLimit(f, r, budget)
	closeErr := f.Close()
	// 强制权限为 0644（不保留归档特殊权限位）
	_ = os.Chmod(target, 0o644)
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if *budget < 0 {
		return errors.New("解压总大小超过上限")
	}
	return nil
}

func copyWithLimit(w io.Writer, r io.Reader, budget *int64) (int64, error) {
	lr := &io.LimitedReader{R: r, N: maxExtractFileSize + 1}
	n, err := io.Copy(w, lr)
	*budget -= n
	if n > maxExtractFileSize {
		return n, errors.New("单个解压文件超过 4GB 上限")
	}
	if *budget < 0 {
		return n, errors.New("解压总大小超过 8GB 上限")
	}
	return n, err
}

func makeExtractDirs(destRoot, target string) error {
	if err := checkNoSymlinkChain(destRoot, filepath.Join(target, "x")); err != nil {
		return err
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return err
	}
	return os.Chmod(target, 0o755)
}

// AutoExtractArchive 解压 zip / 7z / rar / tar / tar.gz / tgz / tar.bz2 / tar.xz / 单文件 .gz 到 destDir。
// 带 Zip Slip / 绝对路径 / 盘符 / 符号链接防护，文件权限 0644、目录 0755，单文件上限 4GB、总量上限 8GB。
// 成功返回 destDir（绝对路径）；失败时清理本次创建的 destDir（或已写入的部分文件）并返回 error。
func AutoExtractArchive(archivePath, destDir string) (string, error) {
	destAbs, err := filepath.Abs(destDir)
	if err != nil {
		return "", err
	}
	// 解压目标目录本身不能是符号链接（否则归档内容会被写到链接指向的外部目录）
	if fi, lerr := os.Lstat(destAbs); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("拒绝解压到符号链接目录: %s", destAbs)
	}
	// 确保 destDir 存在；若失败清理时仅移除本次写入的内容
	_, statErr := os.Stat(destAbs)
	destExisted := statErr == nil

	var written []string
	cleanup := func() {
		if !destExisted {
			_ = os.RemoveAll(destAbs)
			return
		}
		// destDir 预先存在时仅移除本次写入的文件，不破坏调用方原有目录内容。
		for i := len(written) - 1; i >= 0; i-- {
			_ = os.Remove(written[i])
		}
	}
	fail := func(err error) (string, error) {
		cleanup()
		return "", err
	}

	if err := os.MkdirAll(destAbs, 0o755); err != nil {
		return "", fmt.Errorf("创建解压目录失败: %w", err)
	}

	lower := strings.ToLower(archivePath)
	var extractErr error
	budget := maxExtractTotalSize

	switch {
	case strings.HasSuffix(lower, ".zip"):
		extractErr = extractZip(archivePath, destAbs, &budget, &written)
	case strings.HasSuffix(lower, ".7z"):
		extractErr = extract7z(archivePath, destAbs, &budget, &written)
	case strings.HasSuffix(lower, ".rar"):
		extractErr = extractRar(archivePath, destAbs, &budget, &written)
	case strings.HasSuffix(lower, ".tar"):
		f, e := os.Open(archivePath)
		if e != nil {
			extractErr = e
		} else {
			extractErr = extractTar(tar.NewReader(f), destAbs, &budget, &written)
			f.Close()
		}
	case strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz"):
		extractErr = extractGzTar(archivePath, destAbs, &budget, &written)
	case strings.HasSuffix(lower, ".tar.bz2"):
		extractErr = extractBz2Tar(archivePath, destAbs, &budget, &written)
	case strings.HasSuffix(lower, ".tar.xz"):
		extractErr = extractXzTar(archivePath, destAbs, &budget, &written)
	case strings.HasSuffix(lower, ".gz"):
		// 非 .tar.gz 的单个 .gz 文件：解压到 destDir/<去掉 .gz 的名字>
		extractErr = extractSingleGz(archivePath, destAbs, &budget, &written)
	default:
		return fail(fmt.Errorf("不支持的压缩格式: %s", archivePath))
	}
	if extractErr != nil {
		return fail(extractErr)
	}
	return destAbs, nil
}

func extractZip(zipPath, destDir string, budget *int64, written *[]string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("打开 zip 失败: %w", err)
	}
	defer zr.Close()
	if len(zr.File) > maxExtractEntries {
		return fmt.Errorf("归档条目过多（%d，上限 %d）", len(zr.File), maxExtractEntries)
	}
	for _, f := range zr.File {
		mode := f.Mode()
		if mode&os.ModeSymlink != 0 {
			return fmt.Errorf("zip 包含符号链接条目，已拒绝: %s", f.Name)
		}
		target, err := safeExtractTarget(destDir, f.Name)
		if err != nil {
			return err
		}
		if f.FileInfo().IsDir() || strings.HasSuffix(f.Name, "/") {
			if err := makeExtractDirs(destDir, target); err != nil {
				return err
			}
			continue
		}
		if f.UncompressedSize64 > uint64(maxExtractFileSize) {
			return fmt.Errorf("文件超过大小上限: %s", f.Name)
		}
		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("读取 zip 条目 %s 失败: %w", f.Name, err)
		}
		werr := writeLimitedFile(destDir, target, rc, budget, written)
		cerr := rc.Close()
		if werr != nil {
			return fmt.Errorf("解压 %s 失败: %w", f.Name, werr)
		}
		if cerr != nil {
			return cerr
		}
	}
	return nil
}

func extract7z(p string, destDir string, budget *int64, written *[]string) error {
	r, err := sevenzip.OpenReader(p)
	if err != nil {
		return fmt.Errorf("打开 7z 失败: %w", err)
	}
	defer r.Close()
	if len(r.File) > maxExtractEntries {
		return fmt.Errorf("归档条目过多（%d，上限 %d）", len(r.File), maxExtractEntries)
	}
	for _, f := range r.File {
		mode := f.Mode()
		if mode&os.ModeSymlink != 0 {
			return fmt.Errorf("7z 包含符号链接条目，已拒绝: %s", f.Name)
		}
		target, err := safeExtractTarget(destDir, f.Name)
		if err != nil {
			return err
		}
		if mode.IsDir() || strings.HasSuffix(f.Name, "/") {
			if err := makeExtractDirs(destDir, target); err != nil {
				return err
			}
			continue
		}
		if f.UncompressedSize > uint64(maxExtractFileSize) {
			return fmt.Errorf("文件超过大小上限: %s", f.Name)
		}
		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("打开 7z 条目 %s 失败: %w", f.Name, err)
		}
		werr := writeLimitedFile(destDir, target, rc, budget, written)
		cerr := rc.Close()
		if werr != nil {
			return fmt.Errorf("解压 7z 条目 %s 失败: %w", f.Name, werr)
		}
		if cerr != nil {
			return cerr
		}
	}
	return nil
}

func extractRar(p string, destDir string, budget *int64, written *[]string) error {
	rc, err := rardecode.OpenReader(p)
	if err != nil {
		return fmt.Errorf("打开 rar 失败: %w", err)
	}
	defer rc.Close()
	entries := 0
	for {
		hdr, err := rc.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("读取 rar 条目失败: %w", err)
		}
		if hdr == nil {
			continue
		}
		entries++
		if entries > maxExtractEntries {
			return fmt.Errorf("归档条目过多（上限 %d）", maxExtractEntries)
		}
		mode := hdr.Mode()
		if hdr.LinkType != 0 || mode&os.ModeSymlink != 0 {
			return fmt.Errorf("rar 包含链接条目，已拒绝: %s", hdr.Name)
		}
		target, err := safeExtractTarget(destDir, hdr.Name)
		if err != nil {
			return err
		}
		if hdr.IsDir || mode.IsDir() {
			if err := makeExtractDirs(destDir, target); err != nil {
				return err
			}
			continue
		}
		if hdr.UnPackedSize > maxExtractFileSize {
			return fmt.Errorf("文件超过大小上限: %s", hdr.Name)
		}
		if err := writeLimitedFile(destDir, target, rc, budget, written); err != nil {
			return fmt.Errorf("解压 rar 条目 %s 失败: %w", hdr.Name, err)
		}
	}
	return nil
}

func extractTar(tr *tar.Reader, destDir string, budget *int64, written *[]string) error {
	entries := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("读取 tar 失败: %w", err)
		}
		if hdr == nil {
			continue
		}
		entries++
		if entries > maxExtractEntries {
			return fmt.Errorf("归档条目过多（上限 %d）", maxExtractEntries)
		}
		switch hdr.Typeflag {
		case tar.TypeSymlink:
			// 允许包内相对符号链接（如 Node 发行包 bin/npm -> ../lib/node_modules/npm/bin/npm-cli.js），
			// 但链接目标必须解析后仍在 destDir 内；绝对路径 / 逃逸链接一律拒绝。
			target, terr := safeExtractTarget(destDir, hdr.Name)
			if terr != nil {
				return terr
			}
			link := strings.ReplaceAll(hdr.Linkname, "\\", "/")
			if link == "" || strings.HasPrefix(link, "/") || filepath.IsAbs(link) {
				return fmt.Errorf("tar 包含绝对符号链接，已拒绝: %s -> %s", hdr.Name, hdr.Linkname)
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(target), filepath.FromSlash(link)))
			rel, rerr := filepath.Rel(destDir, resolved)
			if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
				return fmt.Errorf("tar 符号链接逃逸目标目录，已拒绝: %s -> %s", hdr.Name, hdr.Linkname)
			}
			if err := checkNoSymlinkChain(destDir, filepath.Join(target, "x")); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if _, lerr := os.Lstat(target); lerr == nil {
				return fmt.Errorf("目标已存在，拒绝覆盖: %s", target)
			}
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return fmt.Errorf("创建 tar 符号链接失败: %w", err)
			}
			*written = append(*written, target)
			continue
		case tar.TypeLink:
			// 硬链接：链接目标同样必须在 destDir 内
			target, terr := safeExtractTarget(destDir, hdr.Name)
			if terr != nil {
				return terr
			}
			linkTarget, lterr := safeExtractTarget(destDir, hdr.Linkname)
			if lterr != nil {
				return fmt.Errorf("tar 硬链接目标非法: %s -> %s: %w", hdr.Name, hdr.Linkname, lterr)
			}
			if err := checkNoSymlinkChain(destDir, filepath.Join(target, "x")); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if _, lerr := os.Lstat(target); lerr == nil {
				return fmt.Errorf("目标已存在，拒绝覆盖: %s", target)
			}
			if err := os.Link(linkTarget, target); err != nil {
				return fmt.Errorf("创建 tar 硬链接失败: %w", err)
			}
			*written = append(*written, target)
			continue
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return fmt.Errorf("tar 包含特殊设备条目，已拒绝: %s", hdr.Name)
		case tar.TypeXGlobalHeader:
			continue
		}
		target, err := safeExtractTarget(destDir, hdr.Name)
		if err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeDir || hdr.FileInfo().IsDir() {
			if err := makeExtractDirs(destDir, target); err != nil {
				return err
			}
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if hdr.Size > maxExtractFileSize {
			return fmt.Errorf("文件超过大小上限: %s", hdr.Name)
		}
		if err := writeLimitedFile(destDir, target, tr, budget, written); err != nil {
			return fmt.Errorf("解压 tar 条目 %s 失败: %w", hdr.Name, err)
		}
	}
	return nil
}

func extractGzTar(p, destDir string, budget *int64, written *[]string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("gzip 头无效: %w", err)
	}
	defer gz.Close()
	return extractTar(tar.NewReader(gz), destDir, budget, written)
}

func extractBz2Tar(p, destDir string, budget *int64, written *[]string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	return extractTar(tar.NewReader(bzip2.NewReader(f)), destDir, budget, written)
}

func extractXzTar(p, destDir string, budget *int64, written *[]string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	xr, err := xz.NewReader(f)
	if err != nil {
		return fmt.Errorf("xz 头无效: %w", err)
	}
	return extractTar(tar.NewReader(xr), destDir, budget, written)
}

func extractSingleGz(p, destDir string, budget *int64, written *[]string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("gzip 头无效: %w", err)
	}
	defer gz.Close()
	base := filepath.Base(p)
	outName := base[:len(base)-3]
	if strings.TrimSpace(outName) == "" {
		outName = "decompressed"
	}
	target, err := safeExtractTarget(destDir, outName)
	if err != nil {
		return err
	}
	return writeLimitedFile(destDir, target, gz, budget, written)
}

// defaultExtractDir 计算默认解压目标目录：
// 若 opts.ExtractDir 非空则作为相对子目录拼到 filepath.Dir(archivePath) 下（拒绝逃逸）；
// 否则为 filepath.Dir(archivePath)/<去掉完整压缩后缀的文件名>。
func defaultExtractDir(archivePath string, opts Options) (string, error) {
	parent := filepath.Dir(archivePath)
	if strings.TrimSpace(opts.ExtractDir) != "" {
		return SafeSubDir(parent, opts.ExtractDir)
	}
	_, base, ok := archiveExtAndBase(filepath.Base(archivePath))
	if !ok || strings.TrimSpace(base) == "" {
		base = sanitizeName(filepath.Base(archivePath))
	}
	// 关键安全点：归档名去掉后缀后可能是 "." / ".."（例如文件名 "...zip" → base ".."），
	// 直接 Join 会逃逸到下载目录的父目录（如 ~/Downloads → ~）。这里强制清洗为纯文件名。
	base = sanitizeName(base)
	if base == "" || base == "." || base == ".." {
		base = "extracted"
	}
	dir := filepath.Join(parent, base)
	rel, rerr := filepath.Rel(parent, dir)
	if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("解压目录逃逸下载目录：%q", base)
	}
	return dir, nil
}

type cappedBuffer struct {
	buf []byte
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	remaining := maxScriptOutput - len(c.buf)
	if remaining > 0 {
		n := remaining
		if n > len(p) {
			n = len(p)
		}
		c.buf = append(c.buf, p[:n]...)
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string { return string(c.buf) }

// postSSRFPolicy 是后处理（脚本 URL / webhook）使用的 SSRF 策略，与 HTTP 下载共用同一套判断。
type postSSRFPolicy struct {
	allowPrivate  bool
	allowLoopback bool
}

// postPolicyForOptions 按任务 Options + 环境变量计算后处理（webhook / 脚本 URL）的 SSRF 策略。
// 注意：webhook 是用户指定的回调地址，其 allowLoopback 仅在 allowPrivate=true 时为 true——
// 下载源是回环并不足以给 webhook 放行任意本地端口。
func postPolicyForOptions(opts Options) postSSRFPolicy {
	allowPrivate := true
	switch {
	case opts.AllowPrivateNetwork || envTruthy(envAllowPrivateNetwork):
		allowPrivate = true
	case opts.BlockPrivateNetwork || envTruthy(envBlockPrivateNetwork):
		allowPrivate = false
	}
	return postSSRFPolicy{allowPrivate: allowPrivate, allowLoopback: allowPrivate}
}

// defaultPostSSRFPolicy 用于没有任务 Options 的独立调用（如裸 SendWebhooks）：按环境变量判断。
func defaultPostSSRFPolicy() postSSRFPolicy {
	return postPolicyForOptions(Options{})
}

// RunPostScript 执行下载后脚本（或当 script 为 http(s) URL 时发送 webhook POST）。
// 安全设计：
//   - 不拼 shell 字符串：.sh 用 /bin/sh <script> <path>，.py 用 python3 <script> <path>，其他直接 exec；
//     info.Path 作为独立 argv[1] 传递，即便文件名包含 $(...) 空格引号也不会被 shell 二次求值。
//   - cwd 为 info.Dir，环境变量追加 TTS_TASK_ID/TTS_FILE/TTS_NAME/TTS_DIR/TTS_URL/TTS_STATUS/TTS_EXTRACTED_DIR。
//   - 超时 5 分钟，stdout/stderr 各最多捕获 16KB。
//   - script 必须来自用户显式传入的 Options.PostScript，禁止传入网页内容。
func RunPostScript(ctx context.Context, script string, info PostContext) error {
	return runPostScript(ctx, script, info, defaultPostSSRFPolicy())
}

func runPostScript(ctx context.Context, script string, info PostContext, pol postSSRFPolicy) error {
	script = strings.TrimSpace(script)
	if script == "" {
		return nil
	}
	if strings.HasPrefix(script, "http://") || strings.HasPrefix(script, "https://") {
		payload := map[string]any{
			"taskId":       info.TaskID,
			"name":         info.Name,
			"path":         info.Path,
			"dir":          info.Dir,
			"url":          info.URL,
			"extractedDir": info.ExtractedDir,
			"status":       info.Status,
			"at":           time.Now().Format(time.RFC3339),
		}
		_, err := sendWebhooks(ctx, []string{script}, payload, pol)
		return err
	}

	fi, err := os.Stat(script)
	if err != nil {
		return fmt.Errorf("脚本文件不存在: %s", script)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("脚本路径不是普通文件: %s", script)
	}

	scriptCtx, cancel := context.WithTimeout(ctx, postScriptTimeout)
	defer cancel()

	var cmd *exec.Cmd
	ext := strings.ToLower(filepath.Ext(script))
	switch ext {
	case ".sh":
		shPath, lerr := exec.LookPath("sh")
		if lerr != nil {
			return fmt.Errorf("未找到 /bin/sh: %w", lerr)
		}
		cmd = exec.CommandContext(scriptCtx, shPath, script, info.Path)
	case ".py":
		pyPath, lerr := exec.LookPath("python3")
		if lerr != nil {
			return fmt.Errorf("执行 Python 脚本需要 python3，但未在 PATH 找到: %w", lerr)
		}
		cmd = exec.CommandContext(scriptCtx, pyPath, script, info.Path)
	default:
		absScript, aerr := filepath.Abs(script)
		if aerr != nil {
			return aerr
		}
		cmd = exec.CommandContext(scriptCtx, absScript, info.Path)
	}

	if info.Dir != "" {
		cmd.Dir = info.Dir
	}
	cmd.Env = append(os.Environ(),
		"TTS_TASK_ID="+info.TaskID,
		"TTS_FILE="+info.Path,
		"TTS_NAME="+info.Name,
		"TTS_DIR="+info.Dir,
		"TTS_URL="+info.URL,
		"TTS_STATUS="+info.Status,
		"TTS_EXTRACTED_DIR="+info.ExtractedDir,
	)
	stdout := &cappedBuffer{}
	stderr := &cappedBuffer{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// 避免子进程继承标准输入阻塞
	cmd.Stdin = nil

	err = cmd.Run()
	if scriptCtx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("脚本执行超时（5分钟）: %s; stderr=%s", script, stderr.String())
	}
	if err != nil {
		return fmt.Errorf("脚本执行失败: %w; stderr=%s; stdout=%s", err, stderr.String(), stdout.String())
	}
	return nil
}

// SendWebhooks 向 urls 发送 POST application/json 回调，只允许 http/https。
// 超时 15s，不携带任务敏感请求头；返回 2xx 成功条数。若一条都未成功且有目标则返回 error。
// 独立调用时按环境变量判断 SSRF 策略；引擎内部走 sendWebhooks（与任务/引擎的 SSRF 配置一致）。
func SendWebhooks(ctx context.Context, urls []string, payload map[string]any) (int, error) {
	return sendWebhooks(ctx, urls, payload, defaultPostSSRFPolicy())
}

// webhookRedirectCheck 校验重定向目标（供 CheckRedirect 使用）：禁止非 http(s)、限制次数，
// 并在 SSRF 防护启用时对每一跳重新做内网/回环/元数据检查（防公网地址重定向到内网）。
func webhookRedirectCheck(req *http.Request, via []*http.Request, pol postSSRFPolicy) error {
	if len(via) >= 5 {
		return errors.New("webhook 重定向次数过多")
	}
	if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		return errors.New("webhook 重定向仅允许 http/https")
	}
	if !pol.allowPrivate {
		if err := checkSSRFURL(req.Context(), req.URL, pol.allowPrivate, pol.allowLoopback); err != nil {
			return err
		}
	}
	return nil
}

func sendWebhooks(ctx context.Context, urls []string, payload map[string]any, pol postSSRFPolicy) (int, error) {
	if len(urls) == 0 {
		return 0, nil
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("序列化 webhook payload 失败: %w", err)
	}
	// 基于 DefaultTransport.Clone：保留 ProxyFromEnvironment、TLSHandshakeTimeout、HTTP/2 协商与
	// IdleConnTimeout 默认值；SSRF 防护启用时替换为带过滤的 DialContext。结束后主动 CloseIdleConnections，
	// 避免每次回调新建 Transport 却永不回收 keep-alive 连接与读写 goroutine（fd/goroutine 泄漏）。
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if !pol.allowPrivate {
		tr.DialContext = safeDialContext(pol.allowPrivate, pol.allowLoopback, "")
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Timeout:   webhookTimeout,
		Transport: tr,
		// 禁止跟随重定向到非 http(s) 或携带额外信息；限制最多 5 次
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return webhookRedirectCheck(req, via, pol)
		},
	}

	succeeded := 0
	var errs []string
	validTargets := 0
	for _, raw := range urls {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, perr := url.Parse(raw)
		if perr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Sprintf("非法 webhook URL: %s", raw))
			continue
		}
		validTargets++
		reqCtx, cancel := context.WithTimeout(ctx, webhookTimeout)
		if !pol.allowPrivate {
			if serr := checkSSRFURL(reqCtx, u, pol.allowPrivate, pol.allowLoopback); serr != nil {
				cancel()
				errs = append(errs, fmt.Sprintf("POST %s 被 SSRF 防护拒绝: %v", u.Host, serr))
				continue
			}
		}
		req, rerr := http.NewRequestWithContext(reqCtx, http.MethodPost, raw, bytes.NewReader(body))
		if rerr != nil {
			cancel()
			errs = append(errs, fmt.Sprintf("构造 webhook 请求失败: %v", rerr))
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, derr := client.Do(req)
		if derr != nil {
			cancel()
			errs = append(errs, fmt.Sprintf("POST %s 失败: %v", u.Host, derr))
			continue
		}
		// 丢弃少量响应体并关闭连接
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
		cancel()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			succeeded++
		} else {
			errs = append(errs, fmt.Sprintf("webhook 返回非 2xx 状态: %d", resp.StatusCode))
		}
	}
	if validTargets == 0 && len(errs) > 0 {
		return 0, errors.New(strings.Join(errs, "; "))
	}
	if succeeded == 0 && len(errs) > 0 {
		return 0, fmt.Errorf("webhook 全部失败: %s", strings.Join(errs, "; "))
	}
	return succeeded, nil
}

// RunPostProcess 执行下载完成后的自动解压、下载后脚本与 Webhook。
// 返回 (extractedDir, statusSummary, err)。
//
// 推荐调用方约定：核心文件已下载并落盘到 task.Dir/task.Name；若本函数返回 err != nil，
// 调用方应将 err 与 status 记入 task.PostStatus / task.ExtractedDir，可自行决定是否把任务
// 标记为 failed（Lead 当前在 engine.run 中标记 failed，但不会删除已落盘文件）。
func RunPostProcess(ctx context.Context, task *Task) (extractedDir string, status string, err error) {
	if task == nil {
		return runPostProcess(ctx, nil, defaultPostSSRFPolicy())
	}
	// 与引擎内部一致：尊重 task.Options.BlockPrivateNetwork / AllowPrivateNetwork
	return runPostProcess(ctx, task, postPolicyForOptions(task.Options))
}

// runPostProcess 用引擎当前的 SSRF 策略执行后处理：webhook / 脚本 URL 与 HTTP 下载共用同一策略，
// 开启 blockPrivateNetwork 时同样拦截内网/回环/元数据地址（含重定向目标）。
func (e *Engine) runPostProcess(ctx context.Context, task *Task) (string, string, error) {
	allowPrivate := allowPrivateNetwork(e, task.Options)
	return runPostProcess(ctx, task, postSSRFPolicy{allowPrivate: allowPrivate, allowLoopback: allowPrivate})
}

// runPostProcess 是 RunPostProcess 的内部实现；pol 为 webhook/脚本 URL 的 SSRF 策略。
func runPostProcess(ctx context.Context, task *Task, pol postSSRFPolicy) (extractedDir string, status string, err error) {
	if task == nil {
		return "", "任务为空", errors.New("nil task")
	}
	opts := task.Options
	fullPath := filepath.Join(task.Dir, task.Name)
	if abs, aerr := filepath.Abs(fullPath); aerr == nil {
		fullPath = abs
	}

	fi, statErr := os.Stat(fullPath)
	if statErr != nil {
		return "", "文件不存在", fmt.Errorf("下载文件不存在: %s: %w", fullPath, statErr)
	}

	var notes []string
	archiveDeleted := false

	// 1. 按需自动解压（BT 任务名可能是目录，目录不当压缩包解）
	if opts.AutoExtract && isArchiveName(task.Name) && !fi.IsDir() {
		destDir, derr := defaultExtractDir(fullPath, opts)
		if derr != nil {
			msg := "解压目录计算失败: " + derr.Error()
			return "", msg, errors.New(msg)
		}
		// 解压目录路径上（从任务目录到 destDir）已存在的每一级都不能是符号链接，
		// 否则 extractDir:"link/sub" 之类会被引到任务目录之外（H2）。
		if cerr := checkNoSymlinkChain(filepath.Dir(fullPath), filepath.Join(destDir, "x")); cerr != nil {
			msg := "解压目录不安全: " + cerr.Error()
			return "", msg, errors.New(msg)
		}
		// 记录解压目录是否预先存在：删除任务时只有本次新建的目录才能整目录删除（见 ExtractedOwned）
		destExisted := false
		if _, serr := os.Stat(destDir); serr == nil {
			destExisted = true
		}
		exDir, xerr := AutoExtractArchive(fullPath, destDir)
		if xerr != nil {
			msg := "解压失败: " + xerr.Error()
			return "", msg, errors.New(msg)
		}
		extractedDir = exDir
		task.ExtractedDir = exDir
		task.ExtractedOwned = !destExisted
		notes = append(notes, "已解压到 "+extractedDir)
	}

	// 2. 下载后脚本（或 script 为 URL 时的 webhook）：在删除原压缩包之前执行，
	//    这样 extractDelete 时脚本仍能读到原文件（TTS_FILE），也能通过 TTS_EXTRACTED_DIR 访问解压结果。
	if strings.TrimSpace(opts.PostScript) != "" {
		pinfo := PostContext{
			TaskID:       task.ID,
			Path:         fullPath,
			Name:         filepath.Base(fullPath),
			Dir:          filepath.Dir(fullPath),
			URL:          task.URL,
			ExtractedDir: extractedDir,
			Status:       "completed",
		}
		if serr := runPostScript(ctx, opts.PostScript, pinfo, pol); serr != nil {
			msg := "脚本失败: " + serr.Error()
			if len(notes) > 0 {
				msg = strings.Join(notes, "；") + "；" + msg
			}
			return extractedDir, msg, serr
		}
		notes = append(notes, "脚本执行成功")
	}

	// 3. 解压成功后按需删除原压缩包（放在脚本之后，避免脚本拿到的 TTS_FILE 已被删掉）
	if extractedDir != "" && opts.ExtractDelete {
		if rerr := os.Remove(fullPath); rerr != nil {
			notes = append(notes, "删除原压缩包失败: "+rerr.Error())
		} else {
			archiveDeleted = true
			notes = append(notes, "已删除原压缩包")
		}
	}

	// 4. Webhook 回调
	if len(opts.Webhooks) > 0 {
		var size int64
		if st, serr := os.Stat(fullPath); serr == nil {
			if st.IsDir() {
				// 目录型任务（BT）：给出目录内文件总大小而不是目录 inode 大小
				_ = filepath.WalkDir(fullPath, func(_ string, d os.DirEntry, werr error) error {
					if werr == nil && !d.IsDir() {
						if info, ierr := d.Info(); ierr == nil {
							size += info.Size()
						}
					}
					return nil
				})
			} else {
				size = st.Size()
			}
		} else if archiveDeleted {
			// 压缩包已被 ExtractDelete 删除时 size 记为 0（payload 里 extractedDir 指向解压结果）
			size = 0
		}
		payload := map[string]any{
			"event":        "download.completed",
			"taskId":       task.ID,
			"name":         filepath.Base(fullPath),
			"dir":          filepath.Dir(fullPath),
			"path":         fullPath,
			"url":          task.URL,
			"extractedDir": extractedDir,
			"size":         size,
			"at":           time.Now().Format(time.RFC3339),
		}
		if len(task.Files) > 0 {
			payload["files"] = task.Files
		}
		n, werr := sendWebhooks(ctx, opts.Webhooks, payload, pol)
		if werr != nil {
			msg := fmt.Sprintf("Webhook 失败: %v", werr)
			if len(notes) > 0 {
				msg = strings.Join(notes, "；") + "；" + msg
			}
			return extractedDir, msg, werr
		}
		notes = append(notes, fmt.Sprintf("Webhook 成功 %d 条", n))
	}

	if len(notes) == 0 {
		return extractedDir, "后处理完成", nil
	}
	return extractedDir, strings.Join(notes, "；"), nil
}
