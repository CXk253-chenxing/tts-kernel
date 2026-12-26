package engine

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// runFFmpegForTest 运行测试用 ffmpeg 命令（若环境无 ffmpeg 则跳过测试）。
func runFFmpegForTest(t *testing.T, args ...string) {
	t.Helper()
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg 不可用，跳过 DASH muxer 集成测试")
	}
	fullArgs := append([]string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y"}, args...)
	cmd := exec.Command(ff, fullArgs...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg %v 失败: %v\n%s", args, err, out)
	}
}

// generateDASHConcatFiles 用 ffmpeg -f dash 生成真实 DASH，并把 init+segments 拼成 video.tmp / audio.tmp。
func generateDASHConcatFiles(t *testing.T) (vTmp, aTmp string) {
	t.Helper()
	dir := t.TempDir()
	dashDir := filepath.Join(dir, "dash")
	if err := os.MkdirAll(dashDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mpd := filepath.Join(dashDir, "out.mpd")
	runFFmpegForTest(t,
		"-f", "lavfi", "-i", "testsrc=duration=4:size=160x120:rate=15",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=4",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "15", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "64k",
		"-f", "dash", "-seg_duration", "2",
		"-init_seg_name", "init-$RepresentationID$.m4s",
		"-media_seg_name", "seg-$RepresentationID$-$Number$.m4s",
		mpd,
	)
	entries, err := os.ReadDir(dashDir)
	if err != nil {
		t.Fatal(err)
	}
	var vInits, vSegs, aInits, aSegs []string
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, "init-") && strings.HasSuffix(n, ".m4s") {
			// 通过 mpd 判断哪个是 video/audio，或按文件名编号排序（下面用 mpd 解析更准）
			b, _ := os.ReadFile(filepath.Join(dashDir, n))
			// init 文件本身含 hdlr（vide / soun）可直接识别
			if bytes.Contains(b, []byte("vide")) {
				vInits = append(vInits, filepath.Join(dashDir, n))
			} else {
				aInits = append(aInits, filepath.Join(dashDir, n))
			}
		} else if strings.HasPrefix(n, "seg-") && strings.HasSuffix(n, ".m4s") {
			// seg-<id>-<num>.m4s：根据编号归属到对应 init
			parts := strings.Split(n, "-")
			idPart := parts[1]
			b, _ := os.ReadFile(filepath.Join(dashDir, "init-"+idPart+".m4s"))
			if bytes.Contains(b, []byte("vide")) {
				vSegs = append(vSegs, filepath.Join(dashDir, n))
			} else {
				aSegs = append(aSegs, filepath.Join(dashDir, n))
			}
		}
	}
	if len(vInits) != 1 || len(aInits) != 1 || len(vSegs) == 0 || len(aSegs) == 0 {
		t.Fatalf("DASH 产物不符合预期: vInit=%d aInit=%d vSeg=%d aSeg=%d", len(vInits), len(aInits), len(vSegs), len(aSegs))
	}
	sortStrings(vSegs)
	sortStrings(aSegs)

	concatFiles := func(dst string, files []string) string {
		out := filepath.Join(dir, dst)
		var buf bytes.Buffer
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			buf.Write(b)
		}
		if err := os.WriteFile(out, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return out
	}
	vTmp = concatFiles("video.tmp", append(vInits, vSegs...))
	aTmp = concatFiles("audio.tmp", append(aInits, aSegs...))
	return vTmp, aTmp
}

func sortStrings(s []string) {
	for i := 0; i < len(s); i++ {
		for j := i + 1; j < len(s); j++ {
			if s[j] < s[i] {
				s[i], s[j] = s[j], s[i]
			}
		}
	}
}

func TestMuxDASHPureGo_FFmpegDecode(t *testing.T) {
	vTmp, aTmp := generateDASHConcatFiles(t)
	out := filepath.Join(t.TempDir(), "merged.mp4")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := MuxDASHPureGo(ctx, vTmp, aTmp, out); err != nil {
		t.Fatalf("MuxDASHPureGo 失败: %v", err)
	}
	fi, err := os.Stat(out)
	if err != nil || fi.Size() == 0 {
		t.Fatalf("输出文件无效: %v size=%v", err, fi)
	}
	// 临时文件应已清理
	if _, err := os.Stat(out + ".tmpmux"); !os.IsNotExist(err) {
		t.Fatalf("临时文件未清理: %v", err)
	}

	// ffmpeg 完整解码两条流
	runFFmpegForTest(t, "-v", "error", "-i", out, "-f", "null", "-")

	// ffprobe 验证恰好有 audio + video 两条 stream
	if fp, lerr := exec.LookPath("ffprobe"); lerr == nil {
		cmd := exec.Command(fp, "-v", "error", "-show_entries", "stream=codec_type", "-of", "csv=p=0", out)
		b, perr := cmd.CombinedOutput()
		if perr != nil {
			t.Fatalf("ffprobe 失败: %v %s", perr, b)
		}
		types := strings.Fields(string(b))
		hasV, hasA := false, false
		for _, s := range types {
			s = strings.TrimSpace(s)
			if s == "video" {
				hasV = true
			}
			if s == "audio" {
				hasA = true
			}
		}
		if len(types) != 2 || !hasV || !hasA {
			t.Fatalf("stream 类型不符合预期: %v", types)
		}
	}
}

func TestMuxDASHPureGo_ErrorsAndCancel(t *testing.T) {
	dir := t.TempDir()
	corrupt := filepath.Join(dir, "bad.mp4")
	if err := os.WriteFile(corrupt, []byte("not an mp4 at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	vTmp, aTmp := generateDASHConcatFiles(t)
	out := filepath.Join(dir, "out.mp4")

	// 损坏文件返回 error 且不 panic、不残留临时文件
	if err := MuxDASHPureGo(context.Background(), corrupt, aTmp, out); err == nil {
		t.Fatal("损坏输入应返回 error")
	}
	if _, err := os.Stat(out + ".tmpmux"); !os.IsNotExist(err) {
		t.Fatalf("失败后残留 .tmpmux: %v", err)
	}

	// 普通 progressive MP4（非 fragmented）返回 error 供上层回退 ffmpeg
	prog := filepath.Join(dir, "prog.mp4")
	runFFmpegForTest(t, "-f", "lavfi", "-i", "color=c=blue:s=64x64:d=1", "-c:v", "libx264", "-pix_fmt", "yuv420p", prog)
	if err := MuxDASHPureGo(context.Background(), prog, aTmp, out); err == nil {
		t.Fatal("progressive MP4 输入应返回明确 error")
	}

	// ctx 已取消立即返回
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := MuxDASHPureGo(ctx, vTmp, aTmp, out); err == nil {
		t.Fatal("已取消 ctx 应返回 error")
	}
}

func TestMuxDASHRust_FFmpegDecode(t *testing.T) {
	if findRustTool() == "" {
		t.Skip("未找到 dsh-dl-rs（可设置 TTS_RUST_TOOL）")
	}
	vTmp, aTmp := generateDASHConcatFiles(t)
	out := filepath.Join(t.TempDir(), "merged-rust.mp4")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := MuxDASHRust(ctx, vTmp, aTmp, out); err != nil {
		t.Fatalf("MuxDASHRust 失败: %v", err)
	}
	fi, err := os.Stat(out)
	if err != nil || fi.Size() == 0 {
		t.Fatalf("输出文件无效: %v size=%v", err, fi)
	}
	runFFmpegForTest(t, "-v", "error", "-i", out, "-f", "null", "-")
	if fp, lerr := exec.LookPath("ffprobe"); lerr == nil {
		cmd := exec.Command(fp, "-v", "error", "-show_entries", "stream=codec_type", "-of", "csv=p=0", out)
		b, perr := cmd.CombinedOutput()
		if perr != nil {
			t.Fatalf("ffprobe 失败: %v %s", perr, b)
		}
		types := strings.Fields(string(b))
		if len(types) != 2 {
			t.Fatalf("stream 类型不符合预期: %v", types)
		}
	}
}
