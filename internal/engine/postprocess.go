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
func writeLimitedFile(target string, r io.Reader, budget *int64, written *[]string) error {
	*written = append(*written, target)
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	// 若目标已存在且是符号链接则拒绝，防止通过预先放置的 symlink 逃逸
	if fi, err := os.Lstat(target); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("拒绝覆盖符号链接: %s", target)
		}
		if fi.IsDir() {
			return fmt.Errorf("目标路径已是目录: %s", target)
		}
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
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

func makeExtractDirs(target string) error {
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
			if err := makeExtractDirs(target); err != nil {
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
		werr := writeLimitedFile(target, rc, budget, written)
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
			if err := makeExtractDirs(target); err != nil {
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
		werr := writeLimitedFile(target, rc, budget, written)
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
		mode := hdr.Mode()
		if hdr.LinkType != 0 || mode&os.ModeSymlink != 0 {
			return fmt.Errorf("rar 包含链接条目，已拒绝: %s", hdr.Name)
		}
		target, err := safeExtractTarget(destDir, hdr.Name)
		if err != nil {
			return err
		}
		if hdr.IsDir || mode.IsDir() {
			if err := makeExtractDirs(target); err != nil {
				return err
			}
			continue
		}
		if hdr.UnPackedSize > maxExtractFileSize {
			return fmt.Errorf("文件超过大小上限: %s", hdr.Name)
		}
		if err := writeLimitedFile(target, rc, budget, written); err != nil {
			return fmt.Errorf("解压 rar 条目 %s 失败: %w", hdr.Name, err)
		}
	}
	return nil
}

func extractTar(tr *tar.Reader, destDir string, budget *int64, written *[]string) error {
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
		switch hdr.Typeflag {
		case tar.TypeSymlink, tar.TypeLink, tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return fmt.Errorf("tar 包含链接或特殊设备条目，已拒绝: %s", hdr.Name)
		case tar.TypeXGlobalHeader:
			continue
		}
		target, err := safeExtractTarget(destDir, hdr.Name)
		if err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeDir || hdr.FileInfo().IsDir() {
			if err := makeExtractDirs(target); err != nil {
				return err
			}
			continue
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}
		if hdr.Size > maxExtractFileSize {
			return fmt.Errorf("文件超过大小上限: %s", hdr.Name)
		}
		if err := writeLimitedFile(target, tr, budget, written); err != nil {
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
	return writeLimitedFile(target, gz, budget, written)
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
	return filepath.Join(parent, base), nil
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

// RunPostScript 执行下载后脚本（或当 script 为 http(s) URL 时发送 webhook POST）。
// 安全设计：
//   - 不拼 shell 字符串：.sh 用 /bin/sh <script> <path>，.py 用 python3 <script> <path>，其他直接 exec；
//     info.Path 作为独立 argv[1] 传递，即便文件名包含 $(...) 空格引号也不会被 shell 二次求值。
//   - cwd 为 info.Dir，环境变量追加 TTS_TASK_ID/TTS_FILE/TTS_NAME/TTS_DIR/TTS_URL/TTS_STATUS/TTS_EXTRACTED_DIR。
//   - 超时 5 分钟，stdout/stderr 各最多捕获 16KB。
//   - script 必须来自用户显式传入的 Options.PostScript，禁止传入网页内容。
func RunPostScript(ctx context.Context, script string, info PostContext) error {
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
		_, err := SendWebhooks(ctx, []string{script}, payload)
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
func SendWebhooks(ctx context.Context, urls []string, payload map[string]any) (int, error) {
	if len(urls) == 0 {
		return 0, nil
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("序列化 webhook payload 失败: %w", err)
	}
	client := &http.Client{
		Timeout: webhookTimeout,
		// 禁止跟随重定向到非 http(s) 或携带额外信息；限制最多 5 次
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("webhook 重定向次数过多")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("webhook 重定向仅允许 http/https")
			}
			return nil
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
		if serr := RunPostScript(ctx, opts.PostScript, pinfo); serr != nil {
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
		n, werr := SendWebhooks(ctx, opts.Webhooks, payload)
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
