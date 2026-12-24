package engine

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// sftpHostKeyCallback 校验 SFTP 主机公钥（防 MITM）：
//   - opts.SSHInsecureIgnoreHostKey=true → 显式关闭（不推荐，仅测试/受控环境）
//   - opts.SSHHostKey 非空 → 精确匹配 authorized_keys 行或 SHA256 指纹
//   - 否则用 known_hosts（opts.SSHKnownHosts，默认 ~/.ssh/known_hosts）校验，找不到条目即拒绝
func sftpHostKeyCallback(opts Options) (ssh.HostKeyCallback, error) {
	if opts.SSHInsecureIgnoreHostKey {
		return ssh.InsecureIgnoreHostKey(), nil
	}
	if want := strings.TrimSpace(opts.SSHHostKey); want != "" {
		return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			gotLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
			gotFp := ssh.FingerprintSHA256(key)
			gotB64 := base64.StdEncoding.EncodeToString(key.Marshal())
			if want == gotLine || want == gotFp || want == gotB64 || want == strings.TrimSpace(key.Type()+" "+gotB64) {
				return nil
			}
			return fmt.Errorf("sftp host key mismatch for %s (got %s)", hostname, gotFp)
		}, nil
	}
	// 默认必须校验主机密钥（防 MITM）：
	//   - 未显式配置时使用 ~/.ssh/known_hosts；文件不存在则拒绝，并提示如何显式关闭；
	//   - 只有显式 SSHInsecureIgnoreHostKey=true 才跳过校验（不推荐，仅测试/受控环境）。
	knownHosts := strings.TrimSpace(opts.SSHKnownHosts)
	if knownHosts == "" {
		home, herr := os.UserHomeDir()
		if herr != nil || home == "" {
			return nil, fmt.Errorf("sftp: 未配置 sshHostKey/sshKnownHosts 且无法定位用户目录；请显式设置 sshHostKey/sshKnownHosts，或显式 sshInsecureIgnoreHostKey=true")
		}
		knownHosts = filepath.Join(home, ".ssh", "known_hosts")
		if _, serr := os.Stat(knownHosts); serr != nil {
			return nil, fmt.Errorf("sftp: 需要校验主机密钥：未配置 sshHostKey/sshKnownHosts，且默认 known_hosts（%s）不存在；请配置 sshHostKey/sshKnownHosts，或显式设置 sshInsecureIgnoreHostKey=true（不推荐）", knownHosts)
		}
	}
	cb, err := knownhosts.New(knownHosts)
	if err != nil {
		return nil, fmt.Errorf("sftp: load known_hosts %s: %w", knownHosts, err)
	}
	return cb, nil
}

func dialSFTP(ctx context.Context, u *url.URL, opts Options) (*ssh.Client, *sftp.Client, error) {
	addr := u.Host
	if u.Port() == "" {
		addr += ":22"
	}
	var user string
	var pass string
	if u.User != nil {
		user = u.User.Username()
		pass, _ = u.User.Password()
	}
	var auths []ssh.AuthMethod
	if pass != "" {
		auths = append(auths, ssh.Password(pass))
	}
	keyPath := u.Query().Get("key")
	if keyPath == "" {
		keyPath = opts.Headers["X-SSH-Key"]
	}
	if keyPath != "" {
		fi, serr := os.Stat(keyPath)
		if serr != nil {
			return nil, nil, fmt.Errorf("read ssh key: %w", serr)
		}
		if !fi.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("ssh key must be a regular file: %s", keyPath)
		}
		if fi.Size() > 64<<10 {
			return nil, nil, fmt.Errorf("ssh key file too large: %s", keyPath)
		}
		raw, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, nil, fmt.Errorf("read ssh key: %w", err)
		}
		signer, err := ssh.ParsePrivateKey(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("parse ssh key: %w", err)
		}
		auths = append(auths, ssh.PublicKeys(signer))
	}
	if len(auths) == 0 {
		return nil, nil, fmt.Errorf("sftp needs password in URL or ?key=/path/to/key")
	}
	hostKeyCB, hkErr := sftpHostKeyCallback(opts)
	if hkErr != nil {
		return nil, nil, hkErr
	}
	cfg := &ssh.ClientConfig{
		User:            user,
		Auth:            auths,
		HostKeyCallback: hostKeyCB,
		Timeout:         20 * time.Second,
	}
	sshConn, err := ssh.Dial("tcp", addr, cfg)
	if err != nil {
		return nil, nil, err
	}
	sc, err := sftp.NewClient(sshConn)
	if err != nil {
		_ = sshConn.Close()
		return nil, nil, err
	}
	return sshConn, sc, nil
}

// downloadSFTP 通过 SFTP 下载（单连接 + 断点续传）。
func (e *Engine) downloadSFTP(ctx context.Context, ts *taskState, opts Options) error {
	ts.mu.Lock()
	rawURL := ts.task.URL
	dir := ts.task.Dir
	name := ts.task.Name
	ts.mu.Unlock()
	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	sshConn, sc, err := dialSFTP(ctx, u, opts)
	if err != nil {
		return err
	}
	defer func() { _ = sc.Close(); _ = sshConn.Close() }()

	remotePath := u.Path
	if remotePath == "" || remotePath == "/" {
		return fmt.Errorf("sftp url has no path")
	}
	if name == "" {
		name = sanitizeName(path.Base(remotePath))
		if name == "" {
			name = "download.bin"
		}
	}
	ts.mu.Lock()
	ts.task.Name = name
	ts.mu.Unlock()
	name = e.reserveName(ts)
	finalPath := filepath.Join(dir, name)
	partPath := finalPath + ".part"
	if err := checkNoSymlink(partPath, finalPath); err != nil {
		return err
	}

	fi, statErr := sc.Stat(remotePath)
	var size int64 = -1
	if statErr == nil {
		size = fi.Size()
	}
	ts.mu.Lock()
	ts.task.Name = name
	ts.task.Protocol = string(ProtocolSFTP)
	if size >= 0 {
		ts.task.Total = size
	}
	ts.mu.Unlock()

	fh, err := os.OpenFile(partPath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer fh.Close()
	// 只有本任务之前确实下过数据（Downloaded>0）才复用 .part；新任务不继承同名残留 .part。
	var offset int64
	if ts.task.Downloaded > 0 {
		if sfi, ferr := fh.Stat(); ferr == nil {
			offset = sfi.Size()
		}
	}
	if offset == 0 {
		_ = fh.Truncate(0)
	}
	if size >= 0 && offset > size {
		offset = 0
		_ = fh.Truncate(0)
	}
	ts.mu.Lock()
	ts.done = offset
	ts.mu.Unlock()

	complete := size >= 0 && offset == size && size > 0
	if !complete {
		rf, oerr := sc.Open(remotePath)
		if oerr != nil {
			return oerr
		}
		defer rf.Close()
		if offset > 0 {
			if _, serr := rf.Seek(offset, io.SeekStart); serr != nil {
				return serr
			}
		}
		stop := e.startProgressTicker(ts)
		_, cerr := e.copyToFile(ctx, ts, fh, rf, offset)
		stop()
		if cerr != nil {
			return cerr
		}
	}
	ts.mu.Lock()
	if ts.task.Total == 0 {
		ts.task.Total = ts.done
	}
	total := ts.task.Total
	done := ts.done
	ts.mu.Unlock()
	if total > 0 && done != total {
		return fmt.Errorf("sftp incomplete: got %d want %d", done, total)
	}
	return e.finalizeFile(ts, fh, opts, partPath, finalPath)
}

var _ = strings.Contains
