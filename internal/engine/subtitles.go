package engine

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// subtitleTrack 是 HLS/DASH 里的一条字幕轨。
type subtitleTrack struct {
	lang string // 语言码（小写，如 zh/en）；缺失用 "und"
	name string // 显示名（仅用于日志/去重）
	url  string // 字幕播放列表（HLS）或字幕媒体清单（DASH 时为 nil，用 plan）
	plan *dashPlan
}

// langMatches 判断语言码是否匹配（前缀匹配：zh 命中 zh-Hans/zh_CN）。
func langMatches(want, got string) bool {
	want = strings.ToLower(strings.TrimSpace(want))
	got = strings.ToLower(strings.TrimSpace(got))
	if want == "" || want == "all" || want == "*" {
		return true
	}
	if got == "" {
		got = "und"
	}
	return got == want || strings.HasPrefix(got, want+"-") || strings.HasPrefix(got, want+"_")
}

// wantSubtitles 判断给定语言是否命中 Subtitles 选项（""=不下载；"all"=全部；否则逗号分隔语言码，支持前缀匹配如 zh 命中 zh-Hans）。
func wantSubtitles(opt, lang string) bool {
	opt = strings.TrimSpace(strings.ToLower(opt))
	if opt == "" {
		return false
	}
	if opt == "all" || opt == "*" {
		return true
	}
	l := strings.ToLower(strings.TrimSpace(lang))
	if l == "" {
		l = "und"
	}
	for _, want := range strings.Split(opt, ",") {
		want = strings.TrimSpace(want)
		if want == "" {
			continue
		}
		if l == want || strings.HasPrefix(l, want+"-") || strings.HasPrefix(l, want+"_") {
			return true
		}
	}
	return false
}

// parseHLSSubtitles 从 HLS master 播放列表里提取 TYPE=SUBTITLES 的媒体轨。
func parseHLSSubtitles(text, baseURL string) []subtitleTrack {
	var out []subtitleTrack
	seen := map[string]bool{}
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "#EXT-X-MEDIA:") {
			continue
		}
		attrs := parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-MEDIA:"))
		if !strings.EqualFold(attrs["TYPE"], "SUBTITLES") {
			continue
		}
		uri := strings.TrimSpace(attrs["URI"])
		if uri == "" {
			continue
		}
		u, err := resolveURL(baseURL, uri)
		if err != nil {
			continue
		}
		lang := strings.ToLower(strings.TrimSpace(attrs["LANGUAGE"]))
		if lang == "" {
			lang = "und"
		}
		key := lang + "|" + u
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, subtitleTrack{lang: lang, name: attrs["NAME"], url: u})
	}
	sort.SliceStable(out, func(i, j int) bool {
		// DEFAULT=YES 优先？这里不保留 DEFAULT 属性；按语言排序保证稳定
		return out[i].lang < out[j].lang
	})
	return out
}

// mpdSubtitleDoc 只解析字幕需要的字段（SegmentTemplate/List + lang/contentType/mimeType）。
type mpdSubtitleDoc struct {
	XMLName  xml.Name `xml:"MPD"`
	Duration string   `xml:"mediaPresentationDuration,attr"`
	BaseURL  string   `xml:"BaseURL"`
	Periods  []struct {
		BaseURL        string `xml:"BaseURL"`
		AdaptationSets []struct {
			MimeType        string `xml:"mimeType,attr"`
			ContentType     string `xml:"contentType,attr"`
			Lang            string `xml:"lang,attr"`
			BaseURL         string `xml:"BaseURL"`
			SegmentTemplate *struct {
				Timescale       int64  `xml:"timescale,attr"`
				Duration        int64  `xml:"duration,attr"`
				StartNumber     int64  `xml:"startNumber,attr"`
				Initialization  string `xml:"initialization,attr"`
				Media           string `xml:"media,attr"`
				SegmentTimeline *struct {
					S []struct {
						T int64 `xml:"t,attr"`
						D int64 `xml:"d,attr"`
						R int64 `xml:"r,attr"`
					} `xml:"S"`
				} `xml:"SegmentTimeline"`
			} `xml:"SegmentTemplate"`
			SegmentList *struct {
				Init *struct {
					SourceURL string `xml:"sourceURL,attr"`
				} `xml:"Initialization"`
				URLs []struct {
					Media string `xml:"media,attr"`
				} `xml:"SegmentURL"`
			} `xml:"SegmentList"`
			Representations []struct {
				ID      string `xml:"id,attr"`
				BaseURL string `xml:"BaseURL"`
			} `xml:"Representation"`
		} `xml:"AdaptationSet"`
	} `xml:"Period"`
}

// parseDASHSubtitles 从 MPD 提取文本轨（contentType/mimeType 含 text/vtt/ttml 且 lang 非空）。
func parseDASHSubtitles(text, baseURL string) []subtitleTrack {
	var doc mpdSubtitleDoc
	if err := xml.Unmarshal([]byte(strings.TrimPrefix(text, "\ufeff")), &doc); err != nil {
		return nil
	}
	base := baseURL
	if doc.BaseURL != "" {
		if u, err := resolveURL(baseURL, strings.TrimSpace(doc.BaseURL)); err == nil {
			base = u
		}
	}
	durationSecs, hasDur := isoDurationSeconds(doc.Duration)
	var out []subtitleTrack
	for _, p := range doc.Periods {
		pbase := base
		if p.BaseURL != "" {
			if u, err := resolveURL(pbase, strings.TrimSpace(p.BaseURL)); err == nil {
				pbase = u
			}
		}
		for _, as := range p.AdaptationSets {
			mt := strings.ToLower(as.MimeType + " " + as.ContentType)
			if !strings.Contains(mt, "text") && !strings.Contains(mt, "vtt") && !strings.Contains(mt, "ttml") {
				continue
			}
			lang := strings.ToLower(strings.TrimSpace(as.Lang))
			if lang == "" {
				continue
			}
			abase := pbase
			if as.BaseURL != "" {
				if u, err := resolveURL(abase, strings.TrimSpace(as.BaseURL)); err == nil {
					abase = u
				}
			}
			var plan *dashPlan
			for _, rep := range as.Representations {
				rbase := abase
				if rep.BaseURL != "" {
					if u, err := resolveURL(rbase, strings.TrimSpace(rep.BaseURL)); err == nil {
						rbase = u
					}
				}
				pl := &dashPlan{}
				switch {
				case as.SegmentList != nil:
					if as.SegmentList.Init != nil && as.SegmentList.Init.SourceURL != "" {
						if u, err := resolveURL(rbase, as.SegmentList.Init.SourceURL); err == nil {
							pl.initURI = u
						}
					}
					for _, su := range as.SegmentList.URLs {
						if su.Media == "" {
							continue
						}
						if u, err := resolveURL(rbase, su.Media); err == nil {
							pl.segments = append(pl.segments, u)
						}
					}
				case as.SegmentTemplate != nil:
					t := as.SegmentTemplate
					repLike := mpdRep{ID: rep.ID}
					if t.Initialization != "" {
						if ref, err := dashTemplate(t.Initialization, repLike, 1, 0); err == nil {
							if u, err := resolveURL(rbase, ref); err == nil {
								pl.initURI = u
							}
						}
					}
					if t.Media == "" {
						continue
					}
					tmpl := &mpdSegTemplate{
						Timescale: t.Timescale, Duration: t.Duration, StartNumber: t.StartNumber,
						Initialization: t.Initialization, Media: t.Media,
					}
					if t.SegmentTimeline != nil {
						tm := &mpdTimeline{}
						for _, s := range t.SegmentTimeline.S {
							tm.S = append(tm.S, mpdS{T: s.T, D: s.D, R: s.R})
						}
						tmpl.SegmentTimeline = tm
					}
					nums, times, rerr := resolveSegRefs(tmpl, hasDur, durationSecs)
					if rerr != nil {
						continue
					}
					for i := range nums {
						ref, derr := dashTemplate(t.Media, repLike, nums[i], times[i])
						if derr != nil {
							continue
						}
						if u, err := resolveURL(rbase, ref); err == nil {
							pl.segments = append(pl.segments, u)
						}
					}
				default:
					if rep.BaseURL != "" {
						pl.segments = append(pl.segments, rbase)
					}
				}
				if len(pl.segments) > 0 {
					plan = pl
					break
				}
			}
			if plan != nil {
				out = append(out, subtitleTrack{lang: lang, plan: plan})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].lang < out[j].lang })
	return out
}

// cleanWebVTT 合并多段 WebVTT 时去掉后续段开头的 "WEBVTT" 头与 X-TIMESTAMP-MAP。
func cleanWebVTT(parts [][]byte) []byte {
	var buf bytes.Buffer
	first := true
	for _, p := range parts {
		t := string(p)
		if first {
			buf.WriteString(strings.TrimLeft(t, "\ufeff"))
			first = false
			if !strings.HasSuffix(buf.String(), "\n") {
				buf.WriteString("\n")
			}
			continue
		}
		// 去掉开头的 WEBVTT 行和空行/时间戳映射行
		lines := strings.Split(t, "\n")
		i := 0
		for i < len(lines) {
			l := strings.TrimSpace(lines[i])
			if l == "" || strings.HasPrefix(l, "WEBVTT") || strings.HasPrefix(l, "X-TIMESTAMP-MAP") {
				i++
				continue
			}
			break
		}
		rest := strings.Join(lines[i:], "\n")
		if strings.TrimSpace(rest) == "" {
			continue
		}
		if !strings.HasSuffix(buf.String(), "\n\n") {
			buf.WriteString("\n")
		}
		buf.WriteString(rest)
		if !strings.HasSuffix(buf.String(), "\n") {
			buf.WriteString("\n")
		}
	}
	return buf.Bytes()
}

// downloadSubtitleTrack 拉取一条字幕轨并写入 <dir>/<base>.<lang>.vtt。
// HLS 轨的 url 是字幕播放列表；DASH 轨用 plan（可能含 initURI，ttml 场景暂不支持转换）。
func (e *Engine) downloadSubtitleTrack(ctx context.Context, opts Options, client *http.Client, dir, baseName string, tr subtitleTrack, keyCache map[string][]byte) (string, error) {
	var segs []string
	if tr.plan != nil {
		segs = append(segs, tr.plan.segments...)
	} else if tr.url != "" {
		text, finalURL, err := e.fetchText(ctx, tr.url, opts, client)
		if err != nil {
			return "", fmt.Errorf("字幕播放列表 %s: %w", tr.url, err)
		}
		pl, perr := parseHLS(text, finalURL, 0)
		if perr != nil {
			return "", fmt.Errorf("字幕播放列表解析失败: %w", perr)
		}
		for _, s := range pl.segments {
			segs = append(segs, s.uri)
		}
	}
	if len(segs) == 0 {
		return "", fmt.Errorf("字幕轨没有分片")
	}
	var parts [][]byte
	for _, u := range segs {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return "", err
		}
		applyHeaders(req, opts)
		resp, derr := client.Do(req)
		if derr != nil {
			return "", derr
		}
		data, rerr := readAllLimited(resp.Body, 32<<20)
		_ = resp.Body.Close()
		if rerr != nil {
			return "", rerr
		}
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("字幕分片 HTTP %d", resp.StatusCode)
		}
		parts = append(parts, data)
	}
	out := cleanWebVTT(parts)
	if len(out) == 0 {
		return "", fmt.Errorf("字幕内容为空")
	}
	lang := tr.lang
	if lang == "" {
		lang = "und"
	}
	lang = sanitizeName(lang)
	if lang == "" {
		lang = "und"
	}
	name := baseName + "." + lang + ".vtt"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, out, 0o644); err != nil {
		return "", err
	}
	return name, nil
}

// readAllLimited 读取响应体（带大小上限），供字幕分片等小文件使用。
func readAllLimited(r interface{ Read([]byte) (int, error) }, max int64) ([]byte, error) {
	var buf bytes.Buffer
	tmp := make([]byte, 32<<10)
	var total int64
	for {
		n, err := r.Read(tmp)
		if n > 0 {
			total += int64(n)
			if total > max {
				return nil, fmt.Errorf("响应超过大小上限 %d", max)
			}
			buf.Write(tmp[:n])
		}
		if err != nil {
			if err.Error() == "EOF" {
				return buf.Bytes(), nil
			}
			return buf.Bytes(), err
		}
	}
}

// downloadSubtitlesFor 按 opts.Subtitles 过滤并下载字幕轨；失败不中断主下载，记录到 task.PostStatus。
func (e *Engine) downloadSubtitlesFor(ctx context.Context, ts *taskState, opts Options, client *http.Client, dir, baseName string, tracks []subtitleTrack) {
	if strings.TrimSpace(opts.Subtitles) == "" || len(tracks) == 0 {
		return
	}
	keyCache := map[string][]byte{}
	for _, tr := range tracks {
		if !wantSubtitles(opts.Subtitles, tr.lang) {
			continue
		}
		name, err := e.downloadSubtitleTrack(ctx, opts, client, dir, baseName, tr, keyCache)
		if err != nil {
			ts.mu.Lock()
			note := "字幕 " + tr.lang + " 下载失败: " + err.Error()
			if ts.task.PostStatus == "" {
				ts.task.PostStatus = note
			} else if !strings.Contains(ts.task.PostStatus, note) {
				ts.task.PostStatus += "；" + note
			}
			ts.mu.Unlock()
			continue
		}
		ts.mu.Lock()
		note := "字幕已保存: " + name
		if ts.task.PostStatus == "" {
			ts.task.PostStatus = note
		} else if !strings.Contains(ts.task.PostStatus, note) {
			ts.task.PostStatus += "；" + note
		}
		ts.mu.Unlock()
	}
}
