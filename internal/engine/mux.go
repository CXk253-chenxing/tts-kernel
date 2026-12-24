package engine

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"sort"

	"github.com/Eyevinn/mp4ff/mp4"
)

// trackSamples 保存一条轨的 init trak、trex 以及所有 sample（按解码时间顺序）。
type trackSamples struct {
	trak      *mp4.TrakBox
	trex      *mp4.TrexBox
	timescale uint32
	samples   []mp4.FullSample
	mediaDur  uint64 // 以 track timescale 计的解码总时长
}

// muxTrackID 将源文件中任意 trackID 的轨道统一映射为目标 trackID。
// 若目标文件包含多轨 fragment 也可通过 trackID 参数区分；DASH 单轨文件恒用默认 track。
func collectTrackSamples(ctx context.Context, f *mp4.File, targetID uint32, label string) (*trackSamples, error) {
	if f == nil {
		return nil, fmt.Errorf("%s: 空文件", label)
	}
	if f.Init == nil || f.Init.Moov == nil {
		return nil, fmt.Errorf("%s: 不是 fragmented MP4（缺少 init moov）", label)
	}
	// 优先寻找视频/音频对应 HandlerType 的 trak，否则回退第一条 trak。
	wantHandler := "vide"
	if label == "audio" {
		wantHandler = "soun"
	}
	var trak *mp4.TrakBox
	var origTrackID uint32
	for _, t := range f.Init.Moov.Traks {
		if t.Mdia != nil && t.Mdia.Hdlr != nil && t.Mdia.Hdlr.HandlerType == wantHandler {
			trak = t
			break
		}
	}
	if trak == nil {
		if len(f.Init.Moov.Traks) == 0 || f.Init.Moov.Traks[0] == nil {
			return nil, fmt.Errorf("%s: init moov 中无 trak", label)
		}
		trak = f.Init.Moov.Traks[0]
	}
	if trak.Tkhd == nil || trak.Mdia == nil || trak.Mdia.Mdhd == nil {
		return nil, fmt.Errorf("%s: trak 缺少 tkhd/mdhd", label)
	}
	origTrackID = trak.Tkhd.TrackID

	var srcTrex *mp4.TrexBox
	if f.Init.Moov.Mvex != nil {
		for _, tx := range f.Init.Moov.Mvex.Trexs {
			if tx != nil && tx.TrackID == origTrackID {
				srcTrex = tx
				break
			}
		}
		if srcTrex == nil {
			srcTrex = f.Init.Moov.Mvex.Trex
		}
	}
	if srcTrex == nil {
		srcTrex = mp4.CreateTrex(origTrackID)
	}

	out := &trackSamples{
		trak:      trak,
		trex:      mp4.CreateTrex(targetID),
		timescale: trak.Mdia.Mdhd.Timescale,
	}
	// 继承源 trex 默认参数，trackID 改为目标 ID。
	out.trex.DefaultSampleDescriptionIndex = srcTrex.DefaultSampleDescriptionIndex
	out.trex.DefaultSampleDuration = srcTrex.DefaultSampleDuration
	out.trex.DefaultSampleSize = srcTrex.DefaultSampleSize
	out.trex.DefaultSampleFlags = srcTrex.DefaultSampleFlags
	if out.trex.DefaultSampleDescriptionIndex == 0 {
		out.trex.DefaultSampleDescriptionIndex = 1
	}

	for _, seg := range f.Segments {
		if seg == nil {
			continue
		}
		for _, frag := range seg.Fragments {
			if frag == nil || frag.Moof == nil || frag.Mdat == nil {
				continue
			}
			// GetFullSamples 使用 trex 的 TrackID 匹配 traf，故临时对齐 trex.TrackID。
			matchingTrex := *out.trex
			matchingTrex.TrackID = origTrackID
			ss, err := frag.GetFullSamples(&matchingTrex)
			if err != nil {
				return nil, fmt.Errorf("%s: 读取 fragment samples 失败: %w", label, err)
			}
			for _, s := range ss {
				if uint64(len(s.Data)) != uint64(s.Size) {
					return nil, fmt.Errorf("%s: sample 数据长度不一致（%d != %d），文件可能损坏", label, len(s.Data), s.Size)
				}
				// 防止异常文件将 slice 共享回只读 mdat 后被后续修改影响（这里只读，无问题）。
				out.samples = append(out.samples, s)
			}
		}
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	if len(out.samples) == 0 {
		return nil, fmt.Errorf("%s: 未找到任何媒体 sample", label)
	}
	sort.SliceStable(out.samples, func(i, j int) bool {
		return out.samples[i].DecodeTime < out.samples[j].DecodeTime
	})
	var totalDur uint64
	for _, s := range out.samples {
		totalDur += uint64(s.Dur)
	}
	out.mediaDur = totalDur
	return out, nil
}

func cloneTrakWithID(src *mp4.TrakBox, trackID uint32) (*mp4.TrakBox, error) {
	// 通过 mp4 box 编解码做一次干净深拷贝，避免修改共享指针或 Children 切片。
	var buf bytes.Buffer
	if err := src.Encode(&buf); err != nil {
		return nil, fmt.Errorf("编码 trak 失败: %w", err)
	}
	b, err := mp4.DecodeBox(0, bytes.NewReader(buf.Bytes()))
	if err != nil {
		return nil, fmt.Errorf("深拷贝 trak 失败: %w", err)
	}
	t, ok := b.(*mp4.TrakBox)
	if !ok {
		return nil, fmt.Errorf("深拷贝 trak 类型异常: %T", b)
	}
	t.Tkhd.TrackID = trackID
	// 移除 edts（原文件 edit list 针对原编码偏移，重组 fragment 后保持简单线性时间轴）。
	if t.Edts != nil {
		nc := make([]mp4.Box, 0, len(t.Children))
		for _, c := range t.Children {
			if c.Type() != "edts" {
				nc = append(nc, c)
			}
		}
		t.Children = nc
		t.Edts = nil
	}
	return t, nil
}

func cloneBox(b mp4.Box) (mp4.Box, error) {
	var buf bytes.Buffer
	if err := b.Encode(&buf); err != nil {
		return nil, err
	}
	return mp4.DecodeBox(0, bytes.NewReader(buf.Bytes()))
}

// decodeInputFile 解析输入文件。若为非 fragmented（progressive MP4），返回明确错误以便上层回退 ffmpeg。
func decodeInputFile(ctx context.Context, path, label string) (*mp4.File, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	fh, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("打开 %s 失败: %w", label, err)
	}
	defer fh.Close()
	f, err := mp4.DecodeFile(fh)
	if err != nil {
		return nil, fmt.Errorf("解析 %s MP4 失败: %w", label, err)
	}
	if !f.IsFragmented() || f.Init == nil || f.Init.Moov == nil {
		return nil, fmt.Errorf("%s 不是 fragmented MP4（普通 progressive MP4 请回退外部 ffmpeg）", label)
	}
	return f, nil
}

// MuxDASHPureGo 纯 Go 合并 DASH 分离下载的视频轨文件（vPath）和音频轨文件（aPath）为一个 MP4。
// 输入格式为 init segment + concatenated media segments（fragmented MP4），不做重编码。
// 输出先写 outPath+".tmpmux"，成功后原子 rename 到 outPath；失败清理临时文件。
// 返回的 error 可供上层回退外部 ffmpeg 或保留分离轨。
func MuxDASHPureGo(ctx context.Context, vPath, aPath, outPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fv, err := decodeInputFile(ctx, vPath, "video")
	if err != nil {
		return err
	}
	fa, err := decodeInputFile(ctx, aPath, "audio")
	if err != nil {
		return err
	}

	vs, err := collectTrackSamples(ctx, fv, 1, "video")
	if err != nil {
		return err
	}
	as, err := collectTrackSamples(ctx, fa, 2, "audio")
	if err != nil {
		return err
	}
	if vs.timescale == 0 || as.timescale == 0 {
		return fmt.Errorf("无效的 track timescale: video=%d audio=%d", vs.timescale, as.timescale)
	}

	trakV, err := cloneTrakWithID(vs.trak, 1)
	if err != nil {
		return err
	}
	trakA, err := cloneTrakWithID(as.trak, 2)
	if err != nil {
		return err
	}

	// 计算时长（以 movie timescale 计）
	mvhdBox, err := cloneBox(fv.Init.Moov.Mvhd)
	if err != nil || mvhdBox == nil {
		mvhdBox = mp4.CreateMvhd()
	}
	mvhd, ok := mvhdBox.(*mp4.MvhdBox)
	if !ok || mvhd.Timescale == 0 {
		mvhd = mp4.CreateMvhd()
	}
	movieTS := uint64(mvhd.Timescale)
	durV := (vs.mediaDur*movieTS + uint64(vs.timescale)/2) / uint64(vs.timescale)
	durA := (as.mediaDur*movieTS + uint64(as.timescale)/2) / uint64(as.timescale)
	if durA > durV {
		mvhd.Duration = durA
	} else {
		mvhd.Duration = durV
	}
	mvhd.NextTrackID = 3

	// 组装输出 init segment
	initSeg := mp4.NewMP4Init()
	ftypBox, err := cloneBox(fv.Init.Ftyp)
	if err != nil || ftypBox == nil {
		ftypBox = mp4.CreateFtyp()
	}
	initSeg.AddChild(ftypBox)

	moov := mp4.NewMoovBox()
	moov.AddChild(mvhd)
	moov.AddChild(trakV)
	moov.AddChild(trakA)
	mvex := mp4.NewMvexBox()
	mvex.AddChild(vs.trex)
	mvex.AddChild(as.trex)
	moov.AddChild(mvex)
	initSeg.AddChild(moov)

	outTmp := outPath + ".tmpmux"
	outFile, err := os.OpenFile(outTmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("创建临时输出文件失败: %w", err)
	}
	cleanup := func() {
		_ = outFile.Close()
		_ = os.Remove(outTmp)
	}
	defer func() {
		// 兜底（rename 成功后 Remove(outTmp) 无副作用）
		_ = os.Remove(outTmp)
	}()

	if err := initSeg.Encode(outFile); err != nil {
		cleanup()
		return fmt.Errorf("写入 init segment 失败: %w", err)
	}

	// 按 ~2 秒时间窗口交错合并两条轨的 sample（各自 timescale 独立换算）。
	const chunkSeconds = 2.0
	vi, ai := 0, 0
	var vTime, aTime uint64 // 已加入 fragment 的累计解码时长（各自 track timescale）
	seq := uint32(1)
	for vi < len(vs.samples) || ai < len(as.samples) {
		select {
		case <-ctx.Done():
			cleanup()
			return ctx.Err()
		default:
		}
		boundarySec := float64(seq) * chunkSeconds
		frag, err := mp4.CreateMultiTrackFragment(seq, []uint32{1, 2})
		if err != nil {
			cleanup()
			return fmt.Errorf("创建多轨 fragment 失败: %w", err)
		}
		seq++
		for vi < len(vs.samples) && float64(vTime)/float64(vs.timescale) < boundarySec {
			s := vs.samples[vi]
			if err := frag.AddFullSampleToTrack(s, 1); err != nil {
				cleanup()
				return fmt.Errorf("写入视频 sample 失败: %w", err)
			}
			vTime += uint64(s.Dur)
			vi++
		}
		for ai < len(as.samples) && float64(aTime)/float64(as.timescale) < boundarySec {
			s := as.samples[ai]
			if err := frag.AddFullSampleToTrack(s, 2); err != nil {
				cleanup()
				return fmt.Errorf("写入音频 sample 失败: %w", err)
			}
			aTime += uint64(s.Dur)
			ai++
		}
		if err := frag.Encode(outFile); err != nil {
			cleanup()
			return fmt.Errorf("编码 fragment 失败: %w", err)
		}
	}

	if err := outFile.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("同步输出文件失败: %w", err)
	}
	if err := outFile.Close(); err != nil {
		_ = os.Remove(outTmp)
		return fmt.Errorf("关闭输出文件失败: %w", err)
	}
	if err := os.Rename(outTmp, outPath); err != nil {
		_ = os.Remove(outTmp)
		return fmt.Errorf("重命名输出文件失败: %w", err)
	}
	return nil
}
