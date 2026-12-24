package engine

import (
	"net/url"
	"strings"
)

// 内置 GitHub 加速前缀（公开公益代理，仅供用户显式开启 GithubMirrorAuto 时使用）
var defaultGithubMirrorPrefixes = []string{
	"https://gh-proxy.com/",
	"https://ghfast.top/",
	"https://mirror.ghproxy.com/",
}

// isGithubMirrorableHost 判断主机名是否为允许走 GitHub 镜像前缀拼接的域名。
func isGithubMirrorableHost(host string) bool {
	switch strings.ToLower(host) {
	case "github.com", "www.github.com", "objects.githubusercontent.com",
		"raw.githubusercontent.com", "release-assets.githubusercontent.com":
		return true
	}
	return false
}

func joinMirrorPrefix(prefix, rawURL string) string {
	p := strings.TrimSpace(prefix)
	if p == "" {
		return rawURL
	}
	return strings.TrimRight(p, "/") + "/" + rawURL
}

// ExpandGithubMirrors 为 GitHub release/archive/blob 等链接生成镜像前缀候选列表。
// 非 GitHub URL 或镜像前缀为空时原样返回 []string{rawURL}；GitHub URL 且前缀非空时返回各镜像候选。
func ExpandGithubMirrors(rawURL string, prefixes []string) []string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil || (u.Scheme != "https" && u.Scheme != "http") || !isGithubMirrorableHost(u.Hostname()) {
		return []string{rawURL}
	}
	var out []string
	seen := map[string]bool{}
	for _, p := range prefixes {
		if strings.TrimSpace(p) == "" {
			continue
		}
		m := joinMirrorPrefix(p, rawURL)
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		return []string{rawURL}
	}
	return out
}

// ApplyGithubMirror 根据 Options.GithubMirror / GithubMirrorAuto 为任务注入 GitHub 镜像候选。
// 仅对 GitHub 相关域名生效，避免把普通 URL 拼到镜像站后面。
func ApplyGithubMirror(opts *Options) {
	if opts == nil {
		return
	}
	// 检查 opts.Mirrors 里的原始 GitHub 目标或主目标：AddAuto 调用时只传了 opts，
	// 无法从 opts 直接读主 URL，因此这里把前缀候选拼到已有 GitHub URL 的 Mirrors 上；
	// 若 opts.Mirrors 为空且配置了 GithubMirror，则把前缀本身作为可探测候选
	// （真正的主 URL 拼接由 ExpandAdd 结合 rawURL 完成）。
	prefixes := []string{}
	if strings.TrimSpace(opts.GithubMirror) != "" {
		prefixes = append(prefixes, opts.GithubMirror)
	}
	if opts.GithubMirrorAuto {
		prefixes = append(prefixes, defaultGithubMirrorPrefixes...)
	}
	if len(prefixes) == 0 {
		return
	}
	// 把前缀本身也作为兜底候选放入 Mirrors 最前（具体 URL 拼接见 ExpandAdd 的 githubMirrorsForURL）
	var bare []string
	for _, p := range prefixes {
		bare = append(bare, strings.TrimRight(strings.TrimSpace(p), "/")+"/")
	}
	// 若 Mirrors 里已经包含完整 GitHub URL，为其展开镜像候选并置于最前
	var extra []string
	var kept []string
	for _, m := range opts.Mirrors {
		u, err := url.Parse(m)
		if err == nil && u != nil && isGithubMirrorableHost(u.Hostname()) {
			for _, c := range ExpandGithubMirrors(m, prefixes) {
				if c != m {
					extra = append(extra, c)
				}
			}
			kept = append(kept, m)
		} else {
			kept = append(kept, m)
		}
	}
	opts.Mirrors = dedupeResolverStrings(append(append(extra, kept...), bare...))
}

// githubMirrorsForURL 为具体主 URL 生成 GithubMirror / GithubMirrorAuto 对应的镜像 URL 列表。
func githubMirrorsForURL(rawURL string, opts Options) []string {
	u, err := url.Parse(rawURL)
	if err != nil || u == nil || !isGithubMirrorableHost(u.Hostname()) {
		return nil
	}
	var prefixes []string
	if strings.TrimSpace(opts.GithubMirror) != "" {
		prefixes = append(prefixes, opts.GithubMirror)
	}
	if opts.GithubMirrorAuto {
		prefixes = append(prefixes, defaultGithubMirrorPrefixes...)
	}
	return ExpandGithubMirrors(rawURL, prefixes)
}
