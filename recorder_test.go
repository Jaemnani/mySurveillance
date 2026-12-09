package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func testFFmpeg(t *testing.T) string {
	for _, p := range []string{filepath.Join("third_party", "ffmpeg", "ffmpeg.exe"), "ffmpeg"} {
		if abs, err := exec.LookPath(p); err == nil {
			abs, _ = filepath.Abs(abs)
			return abs
		}
	}
	t.Skip("ffmpeg not available")
	return ""
}

func TestVideoCodecRe(t *testing.T) {
	out := "Input #0, rtsp, from 'rtsp://x':\n  Stream #0:0: Video: hevc (Main), yuv420p(tv), 2880x1620, 15 fps\n  Stream #0:1: Audio: aac (LC), 16000 Hz\n"
	if m := videoCodecRe.FindStringSubmatch(out); m == nil || m[1] != "hevc" {
		t.Fatalf("got %v", m)
	}
}

// Stored-as-is video must end up playable on Apple devices: H.265 needs the
// hvc1 tag in recordings. Live segments are fMP4 for every codec, including
// when the codec probe failed ("") on an H.265 camera.
func TestCopyOutputTags(t *testing.T) {
	ff := testFFmpeg(t)
	for _, tc := range []struct{ name, codec, encoder, wantTag, liveFile string }{
		{"hevc", "hevc", "libx265", "hvc1", "init.mp4"},
		{"h264", "h264", "libx264", "avc1", "init.mp4"},
		{"hevc-unprobed", "", "libx265", "hev1", "init.mp4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "src.ts")
			if out, err := exec.Command(ff, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=15",
				"-f", "lavfi", "-i", "sine", "-t", "5", "-c:v", tc.encoder, "-preset", "ultrafast", "-g", "15",
				"-c:a", "aac", "-f", "mpegts", src).CombinedOutput(); err != nil {
				t.Skipf("cannot create %s source: %v %s", tc.encoder, err, out)
			}
			s := spec{Cam: Camera{ID: "c", Type: "rtsp", URL: "rtsp://unused/", Audio: true}, StorageDir: dir, SegmentSec: 300, FFmpeg: ff}
			args := buildArgs(s, tc.codec)
			outArgs := args[slices.Index(args, "-map"):] // everything after the camera input
			for _, d := range []string{recSubdir, liveSubdir} {
				os.MkdirAll(filepath.Join(dir, d, "c"), 0o755)
			}
			cmd := exec.Command(ff, append([]string{"-v", "error", "-i", src}, outArgs...)...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("ffmpeg failed: %v\n%s", err, out)
			}
			recs, _ := filepath.Glob(filepath.Join(dir, recSubdir, "c", "*.mp4"))
			if len(recs) == 0 {
				t.Fatal("no recording written")
			}
			info, _ := exec.Command(ff, "-hide_banner", "-i", recs[0]).CombinedOutput()
			if !strings.Contains(string(info), "("+tc.wantTag+" /") {
				t.Errorf("recording tag: want %s in:\n%s", tc.wantTag, info)
			}
			if _, err := os.Stat(filepath.Join(dir, liveSubdir, "c", tc.liveFile)); err != nil {
				t.Errorf("live output %s missing", tc.liveFile)
			}
			if _, err := os.Stat(filepath.Join(dir, liveSubdir, "c", "index.m3u8")); err != nil {
				t.Error("live playlist missing")
			}
			// a failed probe is corrected from the live output's init segment
			if want, got := strings.TrimPrefix(tc.encoder, "lib"), liveCodec(filepath.Join(dir, liveSubdir, "c")); got != map[string]string{"x265": "hevc", "x264": "h264"}[want] {
				t.Errorf("liveCodec = %q for %s", got, tc.encoder)
			}
			// the recording must be seekable as a byte-range playlist (the file may end with a small index box)
			idx, err := indexFMP4(recs[0])
			if err != nil {
				t.Fatalf("indexFMP4: %v", err)
			}
			fi, _ := os.Stat(recs[0])
			var total float64
			end := idx.InitLen
			for _, sg := range idx.Segs {
				if sg.Off != end {
					t.Errorf("segment at %d, want %d", sg.Off, end)
				}
				end, total = sg.Off+sg.Len, total+sg.Dur
			}
			if fi.Size()-end > 4096 || end > fi.Size() || total < 4 || total > 7 || len(idx.Segs) < 2 {
				t.Errorf("index covers %d of %d bytes, %.1fs in %d segments", end, fi.Size(), total, len(idx.Segs))
			}
			if pl := idx.m3u8("x.mp4"); !strings.Contains(pl, `#EXT-X-MAP:URI="x.mp4"`) || !strings.HasSuffix(pl, "#EXT-X-ENDLIST\n") {
				t.Errorf("playlist: %s", pl)
			}
		})
	}
}
