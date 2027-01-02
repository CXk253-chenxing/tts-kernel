package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWantSubtitles(t *testing.T) {
	cases := []struct {
		opt, lang string
		want      bool
	}{
		{"", "zh", false},
		{"all", "zh", true},
		{"zh", "zh", true},
		{"zh", "zh-Hans", true},
		{"zh,en", "en", true},
		{"zh,en", "ja", false},
		{"ZH", "zh", true},
	}
	for _, tc := range cases {
		if got := wantSubtitles(tc.opt, tc.lang); got != tc.want {
			t.Errorf("wantSubtitles(%q,%q)=%v want %v", tc.opt, tc.lang, got, tc.want)
		}
	}
}

func TestHLSSubtitlesDownload(t *testing.T) {
	seg := makePayload(64 << 10)
	vtt1 := "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\n你好\n"
	vtt2 := "WEBVTT\n\n00:00:02.000 --> 00:00:04.000\n世界\n"
	mux := http.NewServeMux()
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n"+
			"#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",LANGUAGE=\"zh\",NAME=\"中文\",DEFAULT=YES,AUTOSELECT=YES,URI=\"subs_zh.m3u8\"\n"+
			"#EXT-X-STREAM-INF:BANDWIDTH=1000000,SUBTITLES=\"subs\"\nvideo.m3u8\n")
	})
	mux.HandleFunc("/video.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg0.ts\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/seg0.ts", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(seg) })
	mux.HandleFunc("/subs_zh.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nsub0.vtt\n#EXTINF:2.0,\nsub1.vtt\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/sub0.vtt", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, vtt1) })
	mux.HandleFunc("/sub1.vtt", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, vtt2) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	task, err := eng.Add(srv.URL+"/master.m3u8", Options{Dir: dir, Name: "movie.ts", Subtitles: "all"})
	if err != nil {
		t.Fatal(err)
	}
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	data, err := os.ReadFile(filepath.Join(dir, "movie.zh.vtt"))
	if err != nil {
		t.Fatalf("字幕文件未生成: %v (postStatus=%s)", err, done.PostStatus)
	}
	text := string(data)
	if !strings.Contains(text, "你好") || !strings.Contains(text, "世界") {
		t.Fatalf("字幕内容不完整: %q", text)
	}
	if strings.Count(text, "WEBVTT") != 1 {
		t.Fatalf("应只保留一个 WEBVTT 头: %q", text)
	}
	if !strings.Contains(done.PostStatus, "字幕已保存") {
		t.Fatalf("PostStatus 应记录字幕保存: %q", done.PostStatus)
	}
}

func TestHLSSubtitlesLangFilter(t *testing.T) {
	seg := makePayload(16 << 10)
	mux := http.NewServeMux()
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n"+
			"#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",LANGUAGE=\"zh\",NAME=\"中文\",URI=\"subs_zh.m3u8\"\n"+
			"#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",LANGUAGE=\"en\",NAME=\"English\",URI=\"subs_en.m3u8\"\n"+
			"#EXT-X-STREAM-INF:BANDWIDTH=1000000,SUBTITLES=\"subs\"\nvideo.m3u8\n")
	})
	mux.HandleFunc("/video.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg0.ts\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/seg0.ts", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(seg) })
	for _, lang := range []string{"zh", "en"} {
		lang := lang
		mux.HandleFunc("/subs_"+lang+".m3u8", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nsub_%s.vtt\n#EXT-X-ENDLIST\n", lang)
		})
		mux.HandleFunc("/sub_"+lang+".vtt", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\n%s\n", lang)
		})
	}
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	task, err := eng.Add(srv.URL+"/master.m3u8", Options{Dir: dir, Name: "movie.ts", Subtitles: "en"})
	if err != nil {
		t.Fatal(err)
	}
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if _, err := os.Stat(filepath.Join(dir, "movie.en.vtt")); err != nil {
		t.Fatalf("en 字幕未生成: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "movie.zh.vtt")); err == nil {
		t.Fatal("只选了 en，不应生成 zh 字幕")
	}
}

func TestDASHSubtitlesDownload(t *testing.T) {
	video := makePayload(32 << 10)
	mpd := `<?xml version="1.0"?>
<MPD type="static" mediaPresentationDuration="PT4S">
  <Period>
    <AdaptationSet mimeType="video/mp4" contentType="video" segmentAlignment="true">
      <SegmentTemplate timescale="1" duration="4" startNumber="1" initialization="init.mp4" media="v-$Number$.m4s"/>
      <Representation id="v1" bandwidth="100000"/>
    </AdaptationSet>
    <AdaptationSet mimeType="text/vtt" contentType="text" lang="zh">
      <SegmentTemplate timescale="1" duration="2" startNumber="1" media="sub-$Number$.vtt"/>
      <Representation id="s1" bandwidth="1000"/>
    </AdaptationSet>
  </Period>
</MPD>`
	mux := http.NewServeMux()
	mux.HandleFunc("/manifest.mpd", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, mpd) })
	mux.HandleFunc("/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("I")) })
	mux.HandleFunc("/v-1.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(video) })
	mux.HandleFunc("/sub-1.vtt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\n第一段\n")
	})
	mux.HandleFunc("/sub-2.vtt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "WEBVTT\n\n00:00:02.000 --> 00:00:04.000\n第二段\n")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	task, err := eng.Add(srv.URL+"/manifest.mpd", Options{Dir: dir, Name: "clip.mp4", Subtitles: "all", MuxMode: "none"})
	if err != nil {
		t.Fatal(err)
	}
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	data, err := os.ReadFile(filepath.Join(dir, "clip.zh.vtt"))
	if err != nil {
		t.Fatalf("DASH 字幕未生成: %v (postStatus=%s)", err, done.PostStatus)
	}
	text := string(data)
	if !strings.Contains(text, "第一段") || !strings.Contains(text, "第二段") {
		t.Fatalf("DASH 字幕内容不完整: %q", text)
	}
}

func TestDASHAudioLangSelection(t *testing.T) {
	mpd := `<?xml version="1.0"?>
<MPD type="static" mediaPresentationDuration="PT4S">
  <Period>
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <SegmentTemplate timescale="1" duration="4" startNumber="1" initialization="v-init.mp4" media="v-$Number$.m4s"/>
      <Representation id="v1" bandwidth="100000"/>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" contentType="audio" lang="zh">
      <SegmentTemplate timescale="1" duration="4" startNumber="1" initialization="zh-init.mp4" media="zh-$Number$.m4s"/>
      <Representation id="a-zh" bandwidth="128000"/>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" contentType="audio" lang="en">
      <SegmentTemplate timescale="1" duration="4" startNumber="1" initialization="en-init.mp4" media="en-$Number$.m4s"/>
      <Representation id="a-en" bandwidth="192000"/>
    </AdaptationSet>
  </Period>
</MPD>`
	// 默认选最高码率（en 192k）
	_, a, err := parseMPD(mpd, "https://x.test/m.mpd", 0)
	if err != nil || a == nil {
		t.Fatalf("parseMPD: %v", err)
	}
	if !strings.Contains(a.initURI, "en-init") {
		t.Fatalf("默认应选最高码率 en 音轨，got init=%s", a.initURI)
	}
	// 指定 zh：即使 en 码率更高也选 zh
	_, aZh, err := parseMPDWithLang(mpd, "https://x.test/m.mpd", 0, "zh")
	if err != nil || aZh == nil {
		t.Fatalf("parseMPDWithLang: %v", err)
	}
	if !strings.Contains(aZh.initURI, "zh-init") {
		t.Fatalf("audioLang=zh 应选 zh 音轨，got init=%s", aZh.initURI)
	}
	// 指定不存在的语言：回退最高码率（无匹配时 bestAudio 仍为 nil 则 audio=nil）
	_, aNone, _ := parseMPDWithLang(mpd, "https://x.test/m.mpd", 0, "fr")
	if aNone != nil && !strings.Contains(aNone.initURI, "en-init") {
		t.Fatalf("不存在的语言不应选中 zh：%s", aNone.initURI)
	}
}
