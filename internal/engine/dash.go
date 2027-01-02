package engine

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type mpdDoc struct {
	XMLName  xml.Name    `xml:"MPD"`
	Duration string      `xml:"mediaPresentationDuration,attr"`
	BaseURL  string      `xml:"BaseURL"`
	Periods  []mpdPeriod `xml:"Period"`
}

type mpdPeriod struct {
	Duration       string             `xml:"duration,attr"`
	BaseURL        string             `xml:"BaseURL"`
	AdaptationSets []mpdAdaptationSet `xml:"AdaptationSet"`
}

type mpdAdaptationSet struct {
	MimeType        string          `xml:"mimeType,attr"`
	ContentType     string          `xml:"contentType,attr"`
	Lang            string          `xml:"lang,attr"`
	BaseURL         string          `xml:"BaseURL"`
	SegmentTemplate *mpdSegTemplate `xml:"SegmentTemplate"`
	SegmentList     *mpdSegList     `xml:"SegmentList"`
	SegmentBase     *mpdSegmentBase `xml:"SegmentBase"`
	Representations []mpdRep        `xml:"Representation"`
}

type mpdRep struct {
	ID              string          `xml:"id,attr"`
	Bandwidth       int64           `xml:"bandwidth,attr"`
	BaseURL         string          `xml:"BaseURL"`
	SegmentTemplate *mpdSegTemplate `xml:"SegmentTemplate"`
	SegmentList     *mpdSegList     `xml:"SegmentList"`
	SegmentBase     *mpdSegmentBase `xml:"SegmentBase"`
}

type mpdSegmentBase struct {
	IndexRange string  `xml:"indexRange,attr"`
	Timescale  int64   `xml:"timescale,attr"`
	Init       *mpdSBI `xml:"Initialization"`
}

type mpdSBI struct {
	Range string `xml:"range,attr"`
}

type mpdSegTemplate struct {
	Timescale       int64        `xml:"timescale,attr"`
	Duration        int64        `xml:"duration,attr"`
	StartNumber     int64        `xml:"startNumber,attr"`
	Initialization  string       `xml:"initialization,attr"`
	Media           string       `xml:"media,attr"`
	SegmentTimeline *mpdTimeline `xml:"SegmentTimeline"`
}

type mpdTimeline struct {
	S []mpdS `xml:"S"`
}

type mpdS struct {
	T int64 `xml:"t,attr"`
	D int64 `xml:"d,attr"`
	R int64 `xml:"r,attr"`
}

type mpdSegList struct {
	Init *mpdInit    `xml:"Initialization"`
	URLs []mpdSegURL `xml:"SegmentURL"`
}

type mpdInit struct {
	SourceURL string `xml:"sourceURL,attr"`
}

type mpdSegURL struct {
	Media string `xml:"media,attr"`
}

type dashPlan struct {
	initURI  string
	segments []string
}

func isoDurationSeconds(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "PT") {
		return 0, false
	}
	s = strings.TrimPrefix(s, "PT")
	var total float64
	num := ""
	for _, r := range s {
		switch {
		case (r >= '0' && r <= '9') || r == '.':
			num += string(r)
		case r == 'H' || r == 'M' || r == 'S':
			v, err := strconv.ParseFloat(num, 64)
			if err != nil {
				return 0, false
			}
			num = ""
			switch r {
			case 'H':
				total += v * 3600
			case 'M':
				total += v * 60
			case 'S':
				total += v
			}
		default:
			return 0, false
		}
	}
	return total, true
}

func dashTemplate(tpl string, rep mpdRep, num, timeVal int64) (string, error) {
	// 逐 token 处理 $...$；支持 $$ 转义
	var b strings.Builder
	i := 0
	for i < len(tpl) {
		c := tpl[i]
		if c != '$' {
			b.WriteByte(c)
			i++
			continue
		}
		if i+1 < len(tpl) && tpl[i+1] == '$' {
			b.WriteByte('$')
			i += 2
			continue
		}
		j := strings.IndexByte(tpl[i+1:], '$')
		if j < 0 {
			return "", fmt.Errorf("unterminated template token at %q", tpl[i:])
		}
		token := tpl[i+1 : i+1+j]
		i = i + 1 + j + 1
		name := token
		fmtSpec := ""
		if k := strings.IndexByte(token, '%'); k >= 0 {
			name = token[:k]
			fmtSpec = token[k:]
		}
		var val int64
		valid := true
		switch name {
		case "Number":
			val = num
		case "Time":
			val = timeVal
		case "RepresentationID":
			b.WriteString(rep.ID)
			continue
		case "Bandwidth":
			val = rep.Bandwidth
		default:
			valid = false
		}
		if !valid {
			return "", fmt.Errorf("unsupported DASH template token $%s$", token)
		}
		text := strconv.FormatInt(val, 10)
		if strings.HasPrefix(fmtSpec, "%") && strings.HasSuffix(fmtSpec, "d") {
			width, werr := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(fmtSpec, "%"), "d"))
			if werr == nil {
				if width > 12 {
					width = 12 // 防止 $Number%099999999d$ 之类造成 OOM
				}
				for len(text) < width {
					text = "0" + text
				}
			}
		}
		b.WriteString(text)
	}
	return b.String(), nil
}

// resolveSegRefs 计算 SegmentTemplate 的 (number, time) 序列（支持 SegmentTimeline / $Time$）。
const maxDASHSegments = 200000

func resolveSegRefs(t *mpdSegTemplate, hasDur bool, durationSecs float64) (nums []int64, times []int64, err error) {
	start := t.StartNumber
	if start == 0 {
		start = 1
	}
	if t.SegmentTimeline != nil && len(t.SegmentTimeline.S) > 0 {
		ts := t.Timescale
		if ts == 0 {
			ts = 1
		}
		var maxTime int64
		hasMax := hasDur
		if hasMax {
			maxTime = int64(durationSecs * float64(ts))
		}
		var cur int64
		for idx, s := range t.SegmentTimeline.S {
			if s.T != 0 || (idx == 0 && s.T != 0) {
				cur = s.T
			}
			if s.D <= 0 {
				return nil, nil, fmt.Errorf("SegmentTimeline S@d missing")
			}
			if s.R > maxDASHSegments {
				return nil, nil, fmt.Errorf("SegmentTimeline S@r too large (%d)", s.R)
			}
			if s.R < 0 {
				if !hasMax {
					return nil, nil, fmt.Errorf("SegmentTimeline S@r=-1 requires mediaPresentationDuration")
				}
				for cur < maxTime {
					if len(nums) >= maxDASHSegments {
						return nil, nil, fmt.Errorf("DASH playlist has too many segments (limit %d)", maxDASHSegments)
					}
					nums = append(nums, start+int64(len(nums)))
					times = append(times, cur)
					if cur+s.D < cur {
						return nil, nil, fmt.Errorf("SegmentTimeline time overflow")
					}
					cur += s.D
				}
				continue
			}
			for r := int64(0); r <= s.R; r++ {
				if len(nums) >= maxDASHSegments {
					return nil, nil, fmt.Errorf("DASH playlist has too many segments (limit %d)", maxDASHSegments)
				}
				nums = append(nums, start+int64(len(nums)))
				times = append(times, cur)
				if cur+s.D < cur {
					return nil, nil, fmt.Errorf("SegmentTimeline time overflow")
				}
				cur += s.D
			}
		}
		return nums, times, nil
	}
	if t.Duration <= 0 || !hasDur {
		return nil, nil, fmt.Errorf("cannot determine DASH segment count (need SegmentTimeline, or mediaPresentationDuration + SegmentTemplate@duration)")
	}
	ts := t.Timescale
	if ts == 0 {
		ts = 1
	}
	count := int64(durationSecs*float64(ts)/float64(t.Duration) + 0.999)
	if count <= 0 {
		return nil, nil, fmt.Errorf("DASH segment count is zero")
	}
	if count > maxDASHSegments {
		return nil, nil, fmt.Errorf("DASH segment count too large (%d, limit %d)", count, maxDASHSegments)
	}
	for n := int64(0); n < count; n++ {
		nums = append(nums, start+n)
		times = append(times, n*t.Duration)
	}
	return nums, times, nil
}

// parseMPD 返回 (video, audio) 两个 plan（各自可能为 nil），选最高码率的 video/audio。
func parseMPD(text, baseURL string, maxBW int64) (*dashPlan, *dashPlan, error) {
	return parseMPDWithLang(text, baseURL, maxBW, "")
}

// parseMPDWithLang 同 parseMPD；audioLang 非空时只考虑 lang 匹配（或缺失 lang）的音频 AdaptationSet。
func parseMPDWithLang(text, baseURL string, maxBW int64, audioLang string) (*dashPlan, *dashPlan, error) {
	var doc mpdDoc
	if err := xml.Unmarshal([]byte(strings.TrimPrefix(text, "\ufeff")), &doc); err != nil {
		return nil, nil, fmt.Errorf("invalid MPD: %w", err)
	}
	base := baseURL
	if doc.BaseURL != "" {
		if u, err := resolveURL(baseURL, strings.TrimSpace(doc.BaseURL)); err == nil {
			base = u
		}
	}
	durationSecs, hasDur := isoDurationSeconds(doc.Duration)

	type cand struct {
		rep    mpdRep
		base   string
		tmpl   *mpdSegTemplate
		list   *mpdSegList
		kind   string
		lang   string
		bw     int64
		single bool // SegmentBase：整个 BaseURL 就是一个文件
	}
	var all []cand
	for _, p := range doc.Periods {
		pbase := base
		if p.BaseURL != "" {
			if u, err := resolveURL(pbase, strings.TrimSpace(p.BaseURL)); err == nil {
				pbase = u
			}
		}
		for _, as := range p.AdaptationSets {
			abase := pbase
			if as.BaseURL != "" {
				if u, err := resolveURL(abase, strings.TrimSpace(as.BaseURL)); err == nil {
					abase = u
				}
			}
			kind := "other"
			mt := strings.ToLower(as.MimeType)
			ct := strings.ToLower(as.ContentType)
			switch {
			case strings.Contains(mt, "video") || ct == "video":
				kind = "video"
			case strings.Contains(mt, "audio") || ct == "audio":
				kind = "audio"
			}
			for _, rep := range as.Representations {
				rbase := abase
				if rep.BaseURL != "" {
					if u, err := resolveURL(rbase, strings.TrimSpace(rep.BaseURL)); err == nil {
						rbase = u
					}
				}
				tmpl := rep.SegmentTemplate
				if tmpl == nil {
					tmpl = as.SegmentTemplate
				}
				list := rep.SegmentList
				if list == nil {
					list = as.SegmentList
				}
				single := false
				if tmpl == nil && list == nil {
					sb := rep.SegmentBase
					if sb == nil {
						sb = as.SegmentBase
					}
					if sb == nil || rep.BaseURL == "" {
						continue
					}
					single = true
				}
				all = append(all, cand{rep: rep, base: rbase, tmpl: tmpl, list: list, kind: kind, lang: strings.ToLower(strings.TrimSpace(as.Lang)), bw: rep.Bandwidth, single: single})
			}
		}
	}
	if len(all) == 0 {
		return nil, nil, fmt.Errorf("MPD has no downloadable representation (need SegmentTemplate or SegmentList)")
	}
	// better 在候选里选一个：默认取最高带宽；设了上限则取 ≤ 上限中最高的，都超限取最低的
	better := func(cur, c *cand) bool {
		if cur == nil {
			return true
		}
		if maxBW <= 0 {
			return c.bw > cur.bw
		}
		curOK, cOK := cur.bw <= maxBW, c.bw <= maxBW
		switch {
		case cOK && !curOK:
			return true
		case cOK && curOK:
			return c.bw > cur.bw
		case !cOK && !curOK:
			return c.bw < cur.bw
		}
		return false
	}
	var bestVideo, bestAudio, bestAny *cand
	for i := range all {
		c := &all[i]
		switch c.kind {
		case "video":
			if better(bestVideo, c) {
				bestVideo = c
			}
		case "audio":
			if audioLang != "" && c.lang != "" && !langMatches(audioLang, c.lang) {
				continue
			}
			if better(bestAudio, c) {
				bestAudio = c
			}
		}
		if better(bestAny, c) {
			bestAny = c
		}
	}
	build := func(c *cand) (*dashPlan, error) {
		if c == nil {
			return nil, nil
		}
		resolve := func(ref string) (string, error) { return resolveURL(c.base, ref) }
		plan := &dashPlan{}
		switch {
		case c.single:
			plan.segments = append(plan.segments, c.base)
		case c.list != nil:
			if c.list.Init != nil && c.list.Init.SourceURL != "" {
				u, err := resolve(c.list.Init.SourceURL)
				if err != nil {
					return nil, err
				}
				plan.initURI = u
			}
			for _, su := range c.list.URLs {
				if su.Media == "" {
					continue
				}
				u, err := resolve(su.Media)
				if err != nil {
					return nil, err
				}
				plan.segments = append(plan.segments, u)
			}
		case c.tmpl != nil:
			t := c.tmpl
			if t.Initialization != "" {
				initRef, err := dashTemplate(t.Initialization, c.rep, 1, 0)
				if err != nil {
					return nil, err
				}
				u, err := resolve(initRef)
				if err != nil {
					return nil, err
				}
				plan.initURI = u
			}
			if t.Media == "" {
				return nil, fmt.Errorf("SegmentTemplate missing media attribute")
			}
			nums, times, rerr := resolveSegRefs(t, hasDur, durationSecs)
			if rerr != nil {
				return nil, rerr
			}
			for i := range nums {
				ref, derr := dashTemplate(t.Media, c.rep, nums[i], times[i])
				if derr != nil {
					return nil, derr
				}
				u, uerr := resolve(ref)
				if uerr != nil {
					return nil, uerr
				}
				plan.segments = append(plan.segments, u)
			}
		}
		if len(plan.segments) == 0 {
			return nil, fmt.Errorf("MPD produced no segments")
		}
		return plan, nil
	}
	var vp, ap *dashPlan
	var err error
	if bestVideo != nil {
		if vp, err = build(bestVideo); err != nil {
			return nil, nil, err
		}
	}
	if bestAudio != nil {
		if ap, err = build(bestAudio); err != nil {
			return nil, nil, err
		}
	}
	if vp == nil && ap == nil {
		// 只有 other 类型的 AdaptationSet：用码率最高的一条
		if vp, err = build(bestAny); err != nil {
			return nil, nil, err
		}
	}
	return vp, ap, nil
}

// downloadDASH 下载 DASH（VOD）：单轨走原流程；有 audio+video 两条 AdaptationSet 时
// 两轨都下，优先用 ffmpeg 合成一个 mp4，否则保留 <base>.video.mp4 / <base>.audio.m4a。
func (e *Engine) downloadDASH(ctx context.Context, ts *taskState, opts Options) error {
	ts.mu.Lock()
	rawURL := ts.task.URL
	dir := ts.task.Dir
	name := ts.task.Name
	ts.mu.Unlock()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	client, finishCookies, err := e.clientWithCookies(opts)
	if err != nil {
		return err
	}
	defer finishCookies()
	ts.mu.Lock()
	ts.client = client
	ts.mu.Unlock()

	text, finalURL, err := e.fetchText(ctx, rawURL, opts, client)
	if err != nil {
		return err
	}
	video, audio, err := parseMPDWithLang(text, finalURL, opts.MaxBandwidth, opts.AudioLang)
	if err != nil {
		return err
	}
	if strings.TrimSpace(opts.Subtitles) != "" {
		baseName := name
		if baseName == "" {
			baseName = sanitizeName(path.Base(finalURL))
			baseName = strings.TrimSuffix(baseName, path.Ext(baseName))
		} else {
			baseName = strings.TrimSuffix(baseName, path.Ext(baseName))
		}
		if baseName == "" {
			baseName = "video"
		}
		e.downloadSubtitlesFor(ctx, ts, opts, client, dir, baseName, parseDASHSubtitles(text, finalURL))
	}

	// 单轨：原有流程
	if video == nil || audio == nil {
		plan := video
		if plan == nil {
			plan = audio
		}
		if name == "" {
			base := sanitizeName(path.Base(finalURL))
			base = strings.TrimSuffix(base, path.Ext(base))
			base = sanitizeName(base)
			if base == "" {
				base = "video"
			}
			name = base + ".mp4"
		}
		catDir := applyCategoryToDir(dir, opts, name)
		if catDir != dir {
			if err := checkNoSymlinkChain(dir, filepath.Join(catDir, "x")); err != nil {
				return err
			}
		}
		dir = catDir
		ts.mu.Lock()
		ts.task.Name = name
		ts.task.Dir = dir
		ts.mu.Unlock()
		_ = os.MkdirAll(dir, 0o755)
		name = e.reserveName(ts)
		finalPath := filepath.Join(dir, name)
		partPath := finalPath + ".part"
		if err := checkNoSymlink(partPath, finalPath); err != nil {
			return err
		}
		ts.mu.Lock()
		ts.task.Name = name
		ts.task.Protocol = string(ProtocolDASH)
		ts.done = 0
		ts.mu.Unlock()

		workDir, err := os.MkdirTemp(dir, ".dash-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(workDir)
		stop := e.startProgressTicker(ts)
		defer stop()
		total, err := e.dashPlanToFile(ctx, ts, opts, client, plan, workDir, partPath, opts.Connections)
		if err != nil {
			return err
		}
		ts.mu.Lock()
		ts.task.Total = total
		ts.done = total
		ts.mu.Unlock()
		return e.finalizeFile(ts, mustOpenW(partPath), opts, partPath, finalPath)
	}

	// 双轨（video + audio）
	base := sanitizeName(name)
	if base == "" {
		b := sanitizeName(path.Base(finalURL))
		base = strings.TrimSuffix(b, path.Ext(b))
		if base == "" {
			base = "video"
		}
	}
	baseNoExt := sanitizeName(strings.TrimSuffix(base, filepath.Ext(base)))
	if baseNoExt == "" {
		baseNoExt = "video"
	}
	// 避免覆盖同名文件：为 mp4 预留名字
	catDir := applyCategoryToDir(dir, opts, baseNoExt+".mp4")
	if catDir != dir {
		if err := checkNoSymlinkChain(dir, filepath.Join(catDir, "x")); err != nil {
			return err
		}
	}
	dir = catDir
	_ = os.MkdirAll(dir, 0o755)
	ts.mu.Lock()
	ts.task.Name = baseNoExt + ".mp4"
	ts.task.Dir = dir
	ts.mu.Unlock()
	reservedMp4 := e.reserveName(ts)
	if strings.HasSuffix(reservedMp4, ".mp4") {
		baseNoExt = strings.TrimSuffix(reservedMp4, ".mp4")
	}
	workDir, err := os.MkdirTemp(dir, ".dash-av-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workDir)

	ts.mu.Lock()
	ts.task.Protocol = string(ProtocolDASH)
	ts.done = 0
	ts.mu.Unlock()
	stop := e.startProgressTicker(ts)
	defer stop()

	vPath := filepath.Join(workDir, "video.tmp")
	aPath := filepath.Join(workDir, "audio.tmp")
	// 双轨并行下载：之前 video 下完才下 audio，等于串行两遍。连接数按 3:1 分给视频/音频
	// （总连接数仍受 opts.Connections 约束）；只有 1 个连接时退回顺序下载。
	conns := opts.Connections
	if conns < 1 {
		conns = 1
	}
	if conns > 64 {
		conns = 64
	}
	var vBytes, aBytes int64
	var vErr, aErr error
	if conns < 2 {
		vBytes, vErr = e.dashPlanToFile(ctx, ts, opts, client, video, workDir, vPath, 1)
		if vErr == nil {
			aBytes, aErr = e.dashPlanToFile(ctx, ts, opts, client, audio, workDir, aPath, 1)
		}
	} else {
		vConns := (conns*3 + 3) / 4
		if vConns < 1 {
			vConns = 1
		}
		if vConns >= conns {
			vConns = conns - 1
		}
		aConns := conns - vConns
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			vBytes, vErr = e.dashPlanToFile(runCtx, ts, opts, client, video, workDir, vPath, vConns)
			if vErr != nil {
				cancel()
			}
		}()
		go func() {
			defer wg.Done()
			aBytes, aErr = e.dashPlanToFile(runCtx, ts, opts, client, audio, workDir, aPath, aConns)
			if aErr != nil {
				cancel()
			}
		}()
		wg.Wait()
	}
	if vErr != nil {
		// 音频先失败导致视频收到 context.Canceled 时，优先报告音频的真实错误
		if aErr != nil && errors.Is(vErr, context.Canceled) && !errors.Is(aErr, context.Canceled) {
			return aErr
		}
		return vErr
	}
	if aErr != nil {
		return aErr
	}
	totalBytes := vBytes + aBytes
	ts.mu.Lock()
	ts.task.Total = totalBytes
	ts.done = totalBytes
	ts.mu.Unlock()

	// 合并两轨：muxMode=auto 依次尝试 Rust 流式 mux（低内存）→ 内置纯 Go MP4 muxer → 外部 ffmpeg；
	// muxMode: auto(默认) | purego(仅纯 Go，失败报错) | ffmpeg(仅外部 ffmpeg) | none(不合并，保留分离轨)
	mode := strings.ToLower(strings.TrimSpace(opts.MuxMode))
	if mode == "" {
		mode = "auto"
	}
	if mode != "none" {
		intro := filepath.Join(dir, baseNoExt+".mp4")
		introTmp := filepath.Join(dir, baseNoExt+".mux.tmp")
		if err := checkNoSymlink(intro, introTmp); err != nil {
			return err
		}
		var mergeErr error
		// auto 按输入大小自动选择（实测 aarch64，见 muxAutoOrder）：
		//   小文件（< muxRustMinBytes）纯 Go 更快（省掉 spawn 进程 + 管道开销，0.5MB 输入约快 2×）；
		//   大文件走 Rust 流式 muxer（只保存 sample 元数据，峰值内存恒定 ~3MB；纯 Go 会随输入线性增长，
		//   42MB 输入实测多占约 70MB）。
		// 选定路径失败后依次回退另一条内置路径，再回退外部 ffmpeg。
		for _, step := range muxAutoOrder(mode, vBytes, aBytes) {
			_ = os.Remove(introTmp)
			var err error
			if step == "rust" {
				err = MuxDASHRust(ctx, vPath, aPath, introTmp)
			} else {
				err = MuxDASHPureGo(ctx, vPath, aPath, introTmp)
			}
			if err == nil {
				if rerr := os.Rename(introTmp, intro); rerr == nil {
					return finishMuxedDASH(ts, opts, intro, baseNoExt)
				} else if step == "rust" {
					mergeErr = fmt.Errorf("rust mux 重命名失败: %w", rerr)
				} else {
					mergeErr = rerr
				}
				_ = os.Remove(introTmp)
				if mode == "purego" {
					return fmt.Errorf("内置纯 Go 合并失败: %w", mergeErr)
				}
				continue
			}
			mergeErr = err
			_ = os.Remove(introTmp)
			if mode == "purego" {
				return fmt.Errorf("内置纯 Go 合并失败: %w", err)
			}
		}
		if mode == "auto" || mode == "ffmpeg" {
			if ffmpeg, lerr := exec.LookPath("ffmpeg"); lerr == nil {
				_ = os.Remove(introTmp)
				// 禁止读 stdin、限制协议（只读本地输入文件）
				cmd := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
					"-protocol_whitelist", "file,pipe", "-i", vPath, "-i", aPath, "-c", "copy", "-movflags", "+faststart", introTmp)
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				ffErr := cmd.Run()
				if ffErr == nil {
					ffErr = os.Rename(introTmp, intro)
				} else {
					_ = os.Remove(introTmp)
					mergeErr = fmt.Errorf("ffmpeg: %w (%s)", ffErr, strings.TrimSpace(stderr.String()))
				}
				if ffErr == nil {
					return finishMuxedDASH(ts, opts, intro, baseNoExt)
				}
			} else if mode == "ffmpeg" {
				return fmt.Errorf("muxMode=ffmpeg 但未找到 ffmpeg；可改用 muxMode=auto 使用内置纯 Go 合并")
			}
		}
		if mergeErr != nil {
			ts.mu.Lock()
			ts.task.PostStatus = "音视频合并回退为分离轨: " + mergeErr.Error()
			ts.mu.Unlock()
		}
	}

	// 没有 ffmpeg（或合成失败）：保留分离的两条轨
	ts.mu.Lock()
	ts.task.Name = baseNoExt + ".video.mp4"
	ts.mu.Unlock()
	vName := e.reserveName(ts)
	vFinal := filepath.Join(dir, vName)
	aBase := strings.TrimSuffix(vName, ".video.mp4")
	aFinal := filepath.Join(dir, aBase+".audio.m4a")
	if err := checkNoSymlink(vFinal, aFinal); err != nil {
		return err
	}
	if err := os.Rename(vPath, vFinal); err != nil {
		return err
	}
	if err := os.Rename(aPath, aFinal); err != nil {
		return err
	}
	ts.mu.Lock()
	ts.task.Name = baseNoExt + ".video.mp4"
	ts.task.Files = []string{vFinal, aFinal}
	ts.mu.Unlock()
	return nil
}

// finishMuxedDASH 记录合并后的单文件信息并做可选校验。
func finishMuxedDASH(ts *taskState, opts Options, intro, baseNoExt string) error {
	st, serr := os.Stat(intro)
	if serr != nil {
		return serr
	}
	ts.mu.Lock()
	ts.task.Name = baseNoExt + ".mp4"
	ts.task.Total = st.Size()
	ts.done = st.Size()
	ts.task.Files = nil
	ts.mu.Unlock()
	if raw := opts.Checksum; raw != "" {
		if spec, perr := parseChecksum(raw); perr == nil {
			if verr := verifyChecksum(intro, spec); verr != nil {
				return verr
			}
			ok := true
			ts.mu.Lock()
			ts.task.Verified = &ok
			ts.mu.Unlock()
		}
	}
	return nil
}

func mustOpenW(path string) *os.File {
	f, err := os.OpenFile(path, os.O_RDWR, 0o644)
	if err != nil {
		// 返回一个空文件对象，让上层 finalize 失败时给出明确错误
		f, _ = os.OpenFile(os.DevNull, os.O_RDWR, 0o644)
	}
	return f
}

// dashPlanToFile 下载一个 DASH plan 的所有分片并拼接到 outPath，返回字节数（同时累加 ts.done）。
// connsOverride <= 0 时使用 opts.Connections；双轨并行时由调用方拆分连接数。
// 分片改为流式写盘（不再整段读入内存），并发上限 16。
func (e *Engine) dashPlanToFile(ctx context.Context, ts *taskState, opts Options, client *http.Client, plan *dashPlan, workDir, outPath string, connsOverride int) (int64, error) {
	uris := make([]string, 0, len(plan.segments)+1)
	if plan.initURI != "" {
		uris = append(uris, plan.initURI)
	}
	uris = append(uris, plan.segments...)
	if len(uris) == 0 {
		return 0, fmt.Errorf("empty DASH plan")
	}
	partDir, err := os.MkdirTemp(workDir, "segs-*")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(partDir)

	var next int64 = -1
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	conns := connsOverride
	if conns <= 0 {
		conns = opts.Connections
	}
	if conns < 1 {
		conns = 1
	}
	if conns > len(uris) {
		conns = len(uris)
	}
	if conns > 16 {
		conns = 16 // 流式落盘后单连接内存仅约 256KiB；上限 16 兼顾吞吐与服务器压力
	}
	for w := 0; w < conns; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(atomic.AddInt64(&next, 1))
				if i >= len(uris) {
					return
				}
				segPath := filepath.Join(partDir, fmt.Sprintf("%06d.seg", i))
				written, derr := e.fetchSegmentToFile(ctx, uris[i], segPath, opts, client)
				if derr != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = derr
					}
					mu.Unlock()
					return
				}
				if terr := e.throttle(ctx, ts, written); terr != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = terr
					}
					mu.Unlock()
					return
				}
				ts.mu.Lock()
				ts.done += written
				ts.mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return 0, firstErr
	}
	out, err := os.OpenFile(outPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, err
	}
	defer out.Close()
	var total int64
	for i := 0; i < len(uris); i++ {
		f, oerr := os.Open(filepath.Join(partDir, fmt.Sprintf("%06d.seg", i)))
		if oerr != nil {
			return 0, oerr
		}
		n, cerr := io.Copy(out, f)
		_ = f.Close()
		if cerr != nil {
			return 0, cerr
		}
		total += n
	}
	// 临时分片文件马上会被 mux/ffmpeg 读取，且最终 part 文件在 finalizeFile 会再 Sync；
	// 这里不再对中间文件 fsync（大文件可省掉一次全量刷盘）。
	return total, nil
}

// fetchSegmentToFile 带重试地把一个小文件/分片流式写入 dst（上限 64MiB），返回字节数。
// 与 fetchSmall 不同：不把整个响应读进内存，边读边写盘；失败重试前清空 dst。
func (e *Engine) fetchSegmentToFile(ctx context.Context, rawURL, dst string, opts Options, client *http.Client) (int64, error) {
	var lastErr error
	for attempt := 0; attempt <= opts.Retries; attempt++ {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		_ = os.Remove(dst)
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if rerr != nil {
			return 0, rerr
		}
		req.Header.Set("Accept-Encoding", "identity")
		applyHeaders(req, opts)
		resp, derr := client.Do(req)
		if derr != nil {
			lastErr = retryable("%v", derr)
		} else if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			lastErr = &httpStatusError{status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
			_ = resp.Body.Close()
		} else {
			out, oerr := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
			if oerr != nil {
				_ = resp.Body.Close()
				return 0, oerr
			}
			reader := newIdleTimeoutReader(resp.Body, DefaultIdleTimeout)
			n, serr := streamPlainTo(reader, out, 64<<20, "segment")
			cerr := out.Close()
			_ = reader.Close()
			if serr == nil {
				serr = cerr
			}
			if serr != nil {
				_ = os.Remove(dst)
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

// fetchSmall 带重试的整段 GET。
func (e *Engine) fetchSmall(ctx context.Context, rawURL string, opts Options, client *http.Client) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt <= opts.Retries; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if rerr != nil {
			return nil, rerr
		}
		applyHeaders(req, opts)
		resp, derr := client.Do(req)
		if derr != nil {
			lastErr = retryable("%v", derr)
		} else {
			body, berr := io.ReadAll(io.LimitReader(newIdleTimeoutReader(resp.Body, DefaultIdleTimeout), 64<<20))
			_ = resp.Body.Close()
			if berr != nil {
				lastErr = retryable("%v", berr)
			} else if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
				lastErr = &httpStatusError{status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
			} else {
				return body, nil
			}
		}
		if !isRetryable(lastErr) {
			return nil, lastErr
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff(attempt)):
		}
	}
	return nil, lastErr
}

// muxRustMinBytes 是 auto 模式下「小文件用纯 Go、大文件用 Rust 流式 mux」的切换阈值。
// 实测（aarch64）：0.5MB 输入纯 Go 0.009s vs Rust 0.018s；3MB 0.020s vs 0.026s；
// 12MB 0.058s vs 0.063s（持平）；42MB 时间持平但纯 Go 峰值多占约 70MB，Rust 恒定 ~3MB。
const muxRustMinBytes = 8 << 20

// muxAutoOrder 返回应依次尝试的内置合并路径（不含外部 ffmpeg）。
//   - auto：小文件（< muxRustMinBytes）纯 Go 优先，大文件 Rust 优先；选定路径失败回退另一条。
//   - purego：只用纯 Go。
//   - 其它模式（ffmpeg / none / 未知）：不尝试内置合并，返回 nil。
func muxAutoOrder(mode string, vBytes, aBytes int64) []string {
	switch mode {
	case "purego":
		return []string{"purego"}
	case "auto":
		if vBytes+aBytes >= muxRustMinBytes {
			return []string{"rust", "purego"}
		}
		return []string{"purego", "rust"}
	default:
		return nil
	}
}
